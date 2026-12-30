package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	fHosts = iota
	fProjects
	fServices
	fView // правая панель
)

var program *tea.Program

type (
	tickMsg struct{}
	doneMsg struct{ err error }
	editMsg struct {
		host *Host
		file string
	}
	promptMsg struct {
		question string
		hidden   bool
		reply    chan string
	}
	hostMsg struct {
		name string
		host *Host
		err  error
	}
	listMsg struct {
		host     *Host
		projects []Project
		err      error
	}
	detailMsg struct {
		key, project string
		lines        []string
		declared     []Cont
		cpu          map[string]float64
	}
)

type model struct {
	host          *Host
	hosts         []string
	depth         int
	width, height int

	focus, prev            int
	action, scroll         int
	menu, follow           bool // окно действий; вернуться к сервисам после задачи
	listing, search        bool
	query, logKey          string
	logs                   *output
	logStop                context.CancelFunc
	ticks                  int
	connecting, input      string
	prompt                 *promptMsg
	ed                     *editor
	hostSel, sel, svc      string // выбранные хост, проект, сервис
	filter, note, loading  string
	listErr                error

	projects   []Project
	declared   map[string][]Cont
	cache      map[string][]string // последние детали, показываются сразу
	sum, count map[string]float64

	out     *output
	outName string
	cancel  context.CancelFunc
}

func pid(p Project) string { return p.Name + "|" + p.File }
func cid(c Cont) string    { return c.Name + "|" + c.Service }

func (m model) match(panel int, s string) bool {
	return m.focus != panel || strings.Contains(strings.ToLower(s), strings.ToLower(m.filter))
}

func (m model) hostList() (out []string) {
	for _, h := range append([]string{"local"}, m.hosts...) {
		if m.match(fHosts, h) {
			out = append(out, h)
		}
	}
	if len(out) == 0 && m.filter != "" {
		out = []string{m.filter} // новый адрес: user@host[:port]
	}
	return out
}

func (m model) projectList() (out []Project) {
	for _, p := range m.projects {
		if m.match(fProjects, p.Name+" "+p.File) {
			out = append(out, p)
		}
	}
	return out
}

func (m model) project() (Project, bool) {
	list := m.projectList()
	if len(list) == 0 {
		return Project{}, false
	}
	return list[max(0, slices.IndexFunc(list, func(p Project) bool { return pid(p) == m.sel }))], true
}

func (m model) serviceList() (out []Cont) {
	p, ok := m.project()
	if !ok {
		return nil
	}
	conts := p.Conts
	if len(conts) == 0 {
		conts = m.declared[pid(p)]
	}
	for _, c := range conts {
		if m.match(fServices, c.Name+" "+c.Service) {
			out = append(out, c)
		}
	}
	return out
}

func (m model) service() (Cont, bool) {
	list := m.serviceList()
	if len(list) == 0 {
		return Cont{}, false
	}
	return list[max(0, slices.IndexFunc(list, func(c Cont) bool { return cid(c) == m.svc }))], true
}


func (m model) logsMode() bool { return m.focus >= fServices }

// tail: правая панель следует за концом вывода, а справочный вывод читают с начала.
func (m model) tail() bool {
	if m.out == nil {
		return m.logsMode()
	}
	for _, s := range []string{"TOP", "Inspect", "ENV view", "Image history"} {
		if strings.HasSuffix(m.outName, s) {
			return false
		}
	}
	return true
}

func (m model) detailKey() string {
	p, ok := m.project()
	if !ok || m.logsMode() {
		return ""
	}
	return m.host.name + "|stat|" + pid(p)
}

// syncLogs сразу переключает поток логов на выбранный контейнер.
func (m *model) syncLogs() {
	c, ok := m.service()
	key := ""
	if ok && m.logsMode() && c.ID != "" {
		key = m.host.name + "|" + c.ID + c.State
	}
	if key == m.logKey {
		return
	}
	if m.logStop != nil {
		m.logStop()
	}
	m.logKey, m.logs, m.logStop, m.scroll = key, &output{}, nil, 0
	if key != "" {
		ctx, cancel := context.WithCancel(context.Background())
		m.logStop = cancel
		go followLogs(ctx, m.host, c.ID, m.logs)
	}
}

// detail запускает загрузку сразу, не дожидаясь тика.
func (m *model) detail() tea.Cmd {
	key := m.detailKey()
	if key == "" || key == m.loading {
		return nil
	}
	m.loading = key
	p, _ := m.project()
	host := m.host
	sum, count := maps.Clone(m.sum), maps.Clone(m.count)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		d := detailMsg{key: key, project: pid(p), cpu: map[string]float64{}}
		switch {
		case len(p.Conts) == 0:
			d.declared = host.declared(p)
			d.lines = []string{"Project is not running", p.File}
		default:
			rows := make([][]string, len(p.Conts))
			cpus := make([]float64, len(p.Conts))
			done := make(chan struct{})
			for i, c := range p.Conts {
				go func() { rows[i], cpus[i] = stats(ctx, host.docker, c); done <- struct{}{} }()
			}
			for range p.Conts {
				<-done
			}
			d.lines = []string{p.File, ""}
			for i, r := range rows {
				name := p.Conts[i].Name
				d.cpu[name] = cpus[i]
				d.lines = append(d.lines, statBlock(r, cpus[i], (sum[name]+cpus[i])/(count[name]+1))...)
			}
		}
		return d
	}
}

func (m *model) list() tea.Cmd {
	if m.listing {
		return nil
	}
	m.listing = true
	host, depth := m.host, m.depth
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		all, err := containers(ctx, host.docker)
		return listMsg{host, host.projects(depth, all), err}
	}
}

// use переключает хост и сбрасывает всё, что относилось к прежнему.
func (m *model) use(h *Host) {
	m.stop()
	m.ed = nil
	if m.logStop != nil {
		m.logStop()
	}
	m.logs, m.logKey, m.logStop, m.search, m.query = &output{}, "", nil, false, ""
	m.host, m.focus, m.filter, m.note = h, fProjects, "", ""
	m.projects, m.listErr, m.listing, m.loading = nil, nil, false, ""
	m.declared, m.cache = map[string][]Cont{}, map[string][]string{}
	m.sum, m.count = map[string]float64{}, map[string]float64{}
}

func step[T any](list []T, id func(T) string, sel string, delta int) string {
	if len(list) == 0 {
		return sel
	}
	i := max(0, slices.IndexFunc(list, func(v T) bool { return id(v) == sel }))
	return id(list[max(0, min(len(list)-1, i+delta))])
}

func (m *model) move(delta int) {
	m.scroll = 0
	if m.focus == fProjects || m.focus == fServices {
		m.dismiss()
		if !m.ed.dirty() { // сохранённый файл закрывается вместе со сменой выбора
			m.ed = nil
		}
	}
	switch {
	case m.focus == fHosts:
		m.hostSel = step(m.hostList(), func(s string) string { return s }, m.hostSel, delta)
	case m.focus == fProjects:
		m.sel = step(m.projectList(), pid, m.sel, delta)
		m.svc = ""
		m.sum, m.count = map[string]float64{}, map[string]float64{}
	default:
		m.svc = step(m.serviceList(), cid, m.svc, delta)
	}
}

// pin запоминает выбранное, чтобы смена фильтра или панели его не сбивала.
func (m *model) pin() {
	if p, ok := m.project(); ok {
		m.sel = pid(p)
	}
	if c, ok := m.service(); ok {
		m.svc = cid(c)
	}
	m.filter = ""
}


func (m *model) stop() {
	if m.cancel != nil {
		m.cancel()
		m.out, m.cancel, m.scroll = nil, nil, 0
	}
}

func (m *model) enter() tea.Cmd {
	switch m.focus {
	case fHosts:
		list := m.hostList()
		if m.ed.dirty() {
			m.note = "save or close the editor before switching host"
			return nil
		}
		if len(list) == 0 || m.connecting != "" {
			return nil
		}
		name := step(list, func(s string) string { return s }, m.hostSel, 0)
		m.connecting, m.note = name, ""
		return func() tea.Msg {
			if name == "local" {
				h, err := localHost()
				return hostMsg{name, h, err}
			}
			h, err := connect(name)
			return hostMsg{name, h, err}
		}
	case fProjects:
		if _, ok := m.project(); !ok {
			m.menu = true // пустой список: отсюда доступен Create project
			return nil
		}
		m.pin()
		m.focus = fServices
	default: // сервисы или вывод: открываем действия
		m.pin()
		m.menu = true
	}
	return nil
}

func (m *model) back() tea.Cmd {
	switch {
	case m.connecting != "":
		m.connecting = ""
	case m.search:
		m.search, m.query, m.focus, m.scroll = false, "", m.prev, 0
	case m.out != nil:
		m.stop()
		if m.ed != nil {
			m.focus = fView
		} else {
			m.focus = min(m.focus, fServices)
		}
	case m.ed != nil && m.focus != fView:
		m.focus = fView // Esc возвращает в редактор, не выходя из программы
	case m.filter != "":
		m.pin()
	case m.focus > fHosts:
		m.focus--
	default:
		return tea.Quit
	}
	return nil
}

// dismiss убирает вывод завершённой задачи.
func (m *model) dismiss() {
	if m.out != nil && m.out.done.Load() {
		m.stop()
	}
}

// startSearch включает фильтр логов и передаёт фокус правой панели.
func (m *model) startSearch() {
	if m.out != nil && m.tail() { // Inspect и подобный вывод фильтруется на месте
		m.dismiss()
		if m.out != nil {
			m.note = "a task is still running (esc cancels it)"
			return
		}
	}
	if !m.search {
		m.prev = m.focus
	}
	m.search, m.query, m.scroll, m.focus = true, "", 0, fView
}

// scrollBy листает правую панель: n > 0 вниз. Логи отсчитываются от конца.
func (m *model) scrollBy(n int) {
	if m.tail() {
		n = -n
	}
	_, lines := m.content()
	m.scroll = max(0, min(m.scroll+n, len(lines)-(m.height-3)))
}

// noise: одиночные Ctrl и Alt на Windows приходят как пустые символы.
func noise(k tea.KeyMsg) bool {
	return k.Type == tea.KeyCtrlAt || k.Type == tea.KeyRunes && strings.IndexFunc(string(k.Runes), unicode.IsPrint) < 0
}

func (m *model) answer(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "enter":
		m.prompt.reply <- m.input
		m.prompt = nil
	case "esc", "ctrl+c":
		m.prompt.reply <- ""
		m.prompt = nil
	case "backspace":
		if r := []rune(m.input); len(r) > 0 {
			m.input = string(r[:len(r)-1])
		}
	default:
		if msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace {
			m.input += string(msg.Runes)
		}
	}
	return nil
}

// choose обслуживает окно действий.
func (m *model) choose(key string) tea.Cmd {
	switch key {
	case "up":
		m.action = max(0, m.action-1)
	case "down":
		m.action = min(len(actions)-1, m.action+1)
	case "enter":
		m.menu = false
		return m.run(actions[m.action])
	case "esc":
		m.menu = false
	case "ctrl+c":
		m.stop()
		return tea.Quit
	}
	return nil
}

func (m *model) key(msg tea.KeyMsg) tea.Cmd {
	if m.prompt != nil {
		return m.answer(msg)
	}
	if m.menu {
		return m.choose(msg.String())
	}
	if m.focus == fView && m.editorVisible() {
		return m.editKey(msg)
	}
	switch msg.String() {
	case "ctrl+c":
		m.stop()
		return tea.Quit
	case "up":
		if m.focus == fView {
			m.scrollBy(-1)
		} else {
			m.move(-1)
		}
	case "down":
		if m.focus == fView {
			m.scrollBy(1)
		} else {
			m.move(1)
		}
	case "pgup":
		m.scrollBy(-10)
	case "pgdown":
		m.scrollBy(10)
	case "enter":
		return m.enter()
	case "esc":
		return m.back()
	case "left", "right", "tab", "shift+tab":
		m.pin()
		m.search, m.query = false, ""
		delta := 1
		if msg.String() == "left" || msg.String() == "shift+tab" {
			delta = fView // на одну панель назад по кругу
		}
		m.focus, m.scroll = (m.focus+delta)%(fView+1), 0
	case "backspace":
		if m.search {
			if r := []rune(m.query); len(r) > 0 {
				m.query = string(r[:len(r)-1])
			}
		} else if r := []rune(m.filter); len(r) > 0 {
			m.filter = string(r[:len(r)-1])
		}
	default:
		if msg.Type != tea.KeyRunes && msg.Type != tea.KeySpace {
			break
		}
		if m.search {
			m.query += string(msg.Runes)
		} else if msg.String() == "/" && m.logsMode() {
			m.startSearch()
		} else if m.focus < fView {
			m.filter += string(msg.Runes)
		}
	}
	return nil
}

func tick() tea.Cmd { return tea.Tick(200*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} }) }

func (m model) Init() tea.Cmd { return func() tea.Msg { return tickMsg{} } }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resize()
	case tickMsg:
		m.ticks++
		// задача закончилась: возвращаемся к сервисам, вывод остаётся на экране
		if m.follow && m.out != nil && m.out.done.Load() {
			m.follow = false
			if m.focus == fView && m.ed == nil {
				m.focus = fServices
			}
		}
		var list, detail tea.Cmd
		if m.ticks%5 == 1 {
			list, detail = m.list(), m.detail()
		}
		m.syncLogs()
		return m, tea.Batch(tick(), list, detail)
	case listMsg:
		if msg.host != m.host {
			return m, nil
		}
		m.projects, m.listErr, m.listing = msg.projects, msg.err, false
		if m.sel == "" {
			if p, ok := m.project(); ok {
				m.sel = pid(p)
			}
		}
	case detailMsg:
		if msg.key == m.loading {
			m.loading = ""
		}
		if !strings.HasPrefix(msg.key, m.host.name+"|") {
			return m, nil
		}
		m.cache[msg.key] = msg.lines
		if msg.declared != nil {
			m.declared[msg.project] = msg.declared
		}
		if msg.key == m.detailKey() {
			for name, v := range msg.cpu {
				m.sum[name] += v
				m.count[name]++
			}
		}
		return m, nil // следующее обновление по тику
	case promptMsg:
		if m.prompt != nil {
			msg.reply <- ""
		} else {
			m.prompt, m.input = &msg, ""
		}
	case editMsg:
		cmd = m.open(msg.host, msg.file, Project{Name: filepath.Base(msg.host.dir(msg.file)), File: msg.file})
	case fileMsg:
		m.load(msg)
	case savedMsg:
		if msg.err != nil {
			m.note = "save failed: " + msg.err.Error()
			break
		}
		msg.ed.saved, m.note = msg.text, "saved "+msg.ed.file
		if msg.up && msg.ed.host == m.host {
			m.compose("🔼 Up project", msg.ed.project, "up", "-d", "--remove-orphans")
		}
	default: // служебные сообщения редактора, например вставка из буфера
		if m.ed != nil {
			m.ed.area, cmd = m.ed.area.Update(msg)
		}
	case hostMsg:
		if msg.name != m.connecting { // подключение отменено по Esc
			if msg.host != nil {
				msg.host.close()
			}
			return m, nil
		}
		m.connecting = ""
		if msg.err != nil {
			m.note = msg.err.Error()
			return m, nil
		}
		m.host.close()
		m.use(msg.host)
	case doneMsg:
		m.note = ""
		if msg.err != nil {
			m.note = msg.err.Error()
		}
	case tea.KeyMsg:
		if noise(msg) {
			return m, nil
		}
		cmd = m.key(msg)
	case tea.MouseMsg:
		if m.editorVisible() {
			for i := 0; i < 3; i++ {
				switch msg.Button {
				case tea.MouseButtonWheelUp:
					m.ed.area.CursorUp()
				case tea.MouseButtonWheelDown:
					m.ed.area.CursorDown()
				}
			}
			m.ed.area, cmd = m.ed.area.Update(nil)
			break
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.scrollBy(-3)
		case tea.MouseButtonWheelDown:
			m.scrollBy(3)
		}
	}
	m.syncLogs()
	list, detail := m.list(), m.detail()
	return m, tea.Batch(cmd, list, detail)
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	host, err := localHost()
	check(err)
	depth, err := strconv.Atoi(env("COMPOSE_FIND_DEPTH", "3"))
	check(err)
	m := model{hosts: sshHosts(), depth: depth}
	m.use(host)
	program = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err = program.Run()
	check(err)
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
