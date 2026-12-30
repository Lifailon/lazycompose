package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	marked = lipgloss.NewStyle().Background(lipgloss.Color("3")).Foreground(lipgloss.Color("0"))
	color  = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	green  = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Bold(true)
	gray   = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	red    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	yellow = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	cursor = lipgloss.NewStyle().Background(lipgloss.Color("4")).Foreground(lipgloss.Color("15")).Bold(true)
)

func fit(s string, w int) string {
	s = lipgloss.NewStyle().MaxWidth(w).Render(strings.NewReplacer("\r", "", "\t", "    ").Replace(s))
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

// box рисует панель с заголовком; sel < 0 значит без курсора.
func box(title string, lines []string, sel, from, w, h int, active bool) []string {
	style := gray
	if active {
		style = green
	}
	if sel >= 0 {
		from = max(0, sel-(h-3))
	}
	title = lipgloss.NewStyle().MaxWidth(max(0, w-5)).Render(title)
	out := []string{style.Render("╭─ " + title + " " + strings.Repeat("─", max(0, w-5-lipgloss.Width(title))) + "╮")}
	for i := from; i < from+h-2; i++ {
		line := ""
		if i >= 0 && i < len(lines) {
			line = lines[i]
		}
		line = fit(line, w-2)
		if i == sel && active {
			line = cursor.Render(line)
		}
		edge := "│"
		if rows := h - 2; len(lines) > rows {
			thumb := max(1, rows*rows/len(lines))
			top := max(0, min(from, len(lines)-rows)) * (rows - thumb) / (len(lines) - rows)
			if row := len(out) - 1; row >= top && row < top+thumb {
				edge = "█"
			}
		}
		out = append(out, style.Render("│")+line+style.Render(edge))
	}
	return append(out, style.Render("╰"+strings.Repeat("─", max(0, w-2))+"╯"))
}

func table(rows [][]string) []string {
	var w []int
	for _, r := range rows {
		for i, c := range r {
			if i == len(w) {
				w = append(w, 0)
			}
			w[i] = max(w[i], lipgloss.Width(c))
		}
	}
	out := make([]string, len(rows))
	for n, r := range rows {
		for i, c := range r {
			out[n] += c + strings.Repeat(" ", w[i]-lipgloss.Width(c)+1)
		}
	}
	return out
}

func icon(state string) string {
	switch state {
	case "running":
		return "🟢"
	case "exited", "down":
		return "🔴"
	}
	return "🟡"
}

func bar(percent float64) string {
	n := max(0, min(20, int(percent/5+0.5)))
	return green.Render(strings.Repeat("█", n)) + gray.Render(strings.Repeat("░", 20-n))
}

// statBlock: r = имя, CPU, MEM%, память, сеть, диск, PIDs.
func statBlock(r []string, cpu, avg float64) []string {
	var mem float64
	fmt.Sscanf(r[2], "%f", &mem)
	return []string{
		green.Render("● " + r[0]),
		fmt.Sprintf("  CPU %s %s  avg %.2f%%", bar(cpu), r[1], avg),
		fmt.Sprintf("  MEM %s %s  %s", bar(mem), r[2], r[3]),
		gray.Render(fmt.Sprintf("  NET %s · DISK %s · PIDS %s", r[4], r[5], r[6])), "",
	}
}

func highlight(line string) string {
	low := strings.ToLower(line)
	switch {
	case strings.Contains(line, "\x1b["):
		return line
	case strings.Contains(low, "error") || strings.Contains(low, "fatal"):
		return red.Render(line)
	case strings.Contains(low, "warn"):
		return yellow.Render(line)
	}
	return line
}

func (m model) View() string {
	if m.width < 40 || m.height < 20 {
		return "Enlarge the terminal window"
	}
	h := m.height - 1
	lw := max(28, min(56, m.width/3))
	rw := m.width - lw
	var left, right []string

	{
		var rows [][]string
		sel := 0
		for i, p := range m.projectList() {
			running := 0
			for _, c := range p.Conts {
				if c.State == "running" {
					running++
				}
			}
			state := "down"
			if running > 0 && running == len(p.Conts) {
				state = "running"
			} else if running > 0 {
				state = "partial"
			}
			rows = append(rows, []string{icon(state), p.Name, fmt.Sprintf("%d/%d", running, len(p.Conts))})
			if pid(p) == m.sel {
				sel = i
			}
		}
		hh := max(4, h/5)
		top := (h - hh) / 2
		hosts := m.hostList()
		left = box("Known hosts", hosts, max(0, slices.Index(hosts, m.hostSel)), 0, lw, hh, m.focus == fHosts)
		left = append(left, box("Projects · "+m.host.name, table(rows), sel, 0, lw, top, m.focus == fProjects)...)

		rows, sel = nil, 0
		for i, c := range m.serviceList() {
			name := c.Service
			if c.Name != "" {
				name = c.Name
			}
			rows = append(rows, []string{icon(c.State), name, c.State})
			if cid(c) == m.svc {
				sel = i
			}
		}
		left = append(left, box("Services", table(rows), sel, 0, lw, h-hh-top, m.focus == fServices)...)
		right = m.rightPanel(rw, h)
	}

	for i := range left {
		left[i] += right[i]
	}
	if m.menu {
		m.popup(left)
	}
	status := gray.Render(" ↑↓ select  tab/←→ panels  enter open/run  / filter logs  wheel/pgup/pgdn scroll  esc back")
	if m.editorVisible() && m.focus == fView {
		status = gray.Render(" ctrl+s save  ctrl+r save & up  ctrl+o actions  shift+tab panels  esc close")
	}
	if m.filter != "" {
		status = yellow.Render(" 🔎 "+m.filter) + status
	}
	if m.listErr != nil {
		status = red.Render(" "+m.listErr.Error()) + status
	} else if m.note != "" {
		status = yellow.Render(" "+m.note) + status
	}
	return strings.Join(append(left, fit(status, m.width)), "\n")
}

func (m model) rightPanel(w, h int) []string {
	switch {
	case m.prompt != nil:
		answer := m.input
		if m.prompt.hidden {
			answer = strings.Repeat("*", len([]rune(answer)))
		}
		lines := append(strings.Split(m.prompt.question, "\n"), "", "> "+answer+"▏", "", gray.Render("enter: confirm  esc: cancel"))
		return box("Input", lines, -1, 0, w, h, true)
	case m.connecting != "":
		frame := string([]rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[m.ticks%10])
		return box("Connection", []string{green.Render(frame) + " Connecting to " + m.connecting + "…", "", gray.Render("esc: cancel")}, -1, 0, w, h, true)
	}
	if m.editorVisible() {
		return m.editorBox(w, h)
	}
	title, lines := m.content()
	from := 0
	if m.tail() { // логи показываются с конца
		from = max(0, len(lines)-(h-2)-m.scroll)
		shown := slices.Clone(lines)
		for i := from; i < min(len(shown), from+h-2); i++ {
			shown[i] = highlight(shown[i])
		}
		lines = shown
	} else {
		from = min(m.scroll, max(0, len(lines)-(h-2)))
	}
	return box(title, lines, -1, from, w, h, m.search || m.focus == fView)
}

// popup рисует окно действий по центру поверх панелей.
func (m model) popup(screen []string) {
	c, _ := m.service()
	w, h := min(44, m.width), min(len(actions)+2, len(screen))
	x, y := (m.width-w)/2, (len(screen)-h)/2
	for i, line := range box("Actions · "+c.Service, actions, m.action, 0, w, h, true) {
		old := screen[y+i]
		screen[y+i] = ansi.Truncate(old, x, "") + "\x1b[0m" + line + ansi.TruncateLeft(old, x+w, "")
	}
}

// content возвращает заголовок и строки правой панели.
func (m model) content() (string, []string) {
	p, _ := m.project()
	c, _ := m.service()
	var title string
	var lines []string
	switch {
	case m.out != nil:
		title = m.outName + " (running, esc: cancel)"
		if m.out.done.Load() {
			title = m.outName
		}
		lines = strings.Split(control.ReplaceAllString(m.out.String(), ""), "\n")
	default:
		title = "Stats · " + p.Name
		if m.logsMode() {
			title = "Logs · " + c.Name
		}
		var ok bool
		if m.logsMode() {
			lines = strings.Split(control.ReplaceAllString(m.logs.String(), ""), "\n")
		} else if lines, ok = m.cache[m.detailKey()]; !ok {
			lines = []string{gray.Render("loading…")}
		}
	}
	if m.search { // один фильтр для логов и Inspect
		re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(m.query))
		var found []string
		for _, line := range lines {
			line = color.ReplaceAllString(line, "")
			if m.query == "" {
				found = append(found, line)
			} else if re.MatchString(line) {
				found = append(found, re.ReplaceAllStringFunc(line, func(s string) string { return marked.Render(s) }))
			}
		}
		lines = found
		title = fmt.Sprintf("🔍 %s · %s · %d lines · %s▏", p.Name, c.Service, len(lines), m.query)
	}
	return title, lines
}
