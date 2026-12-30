package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	bcursor "github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

type editor struct {
	area         textarea.Model
	host         *Host
	project      Project
	file, saved  string
	crlf, warned bool
}

type fileMsg struct {
	host    *Host
	file    string
	project Project
	data    []byte
	err     error
}

type savedMsg struct {
	ed   *editor
	text string
	up   bool
	err  error
}

func (e *editor) dirty() bool { return e != nil && e.area.Value() != e.saved }

// open читает файл в фоне; редактор появится по fileMsg.
func (m *model) open(h *Host, file string, p Project) tea.Cmd {
	if m.ed.dirty() {
		m.note = "unsaved changes in the editor"
		return nil
	}
	return func() tea.Msg {
		data, err := h.readFile(file)
		return fileMsg{h, file, p, data, err}
	}
}

func (m *model) load(msg fileMsg) {
	if msg.host != m.host || m.ed.dirty() {
		return
	}
	if msg.err != nil {
		m.note = msg.err.Error()
		return
	}
	text := string(msg.data)
	a := textarea.New()
	a.CharLimit, a.MaxHeight, a.MaxWidth, a.Prompt = 0, 0, 0, ""
	a.Cursor.SetMode(bcursor.CursorStatic)
	a.SetValue(strings.ReplaceAll(text, "\r\n", "\n"))
	a.Focus()
	m.ed = &editor{area: a, host: msg.host, project: msg.project, file: msg.file, crlf: strings.Contains(text, "\r\n")}
	m.ed.saved = m.ed.area.Value()
	m.resize()
	for m.ed.area.Line() > 0 { // курсор в начало файла
		m.ed.area.CursorUp()
	}
	m.ed.area.CursorStart()
	m.ed.area, _ = m.ed.area.Update(nil)
	m.dismiss()
	m.search, m.query, m.focus = false, "", fView
}

func (m *model) resize() {
	if m.ed != nil {
		m.ed.area.SetWidth(m.width - max(28, min(56, m.width/3)) - 2)
		m.ed.area.SetHeight(m.height - 3)
	}
}

func (m model) editorVisible() bool {
	return m.ed != nil && m.out == nil && !m.search && m.prompt == nil && m.connecting == ""
}

func (m *model) save(up bool) tea.Cmd {
	e, text := m.ed, m.ed.area.Value()
	data := text
	if e.crlf {
		data = strings.ReplaceAll(data, "\n", "\r\n")
	}
	m.note = "saving…"
	return func() tea.Msg {
		var err error
		if e.host.ssh == nil {
			err = os.WriteFile(e.file, []byte(data), 0o644)
		} else {
			f, e2 := e.host.sftp.Create(e.file)
			if err = e2; err == nil {
				_, err = f.Write([]byte(data))
				if closeErr := f.Close(); err == nil {
					err = closeErr
				}
			}
		}
		return savedMsg{e, text, up, err}
	}
}

func (m *model) editKey(msg tea.KeyMsg) tea.Cmd {
	e := m.ed
	key := msg.String()
	if (key == "esc" || key == "ctrl+c") && e.dirty() && !e.warned {
		e.warned, m.note = true, "unsaved changes: press again to discard, ctrl+s to save"
		return nil
	}
	e.warned = false
	var cmd tea.Cmd
	switch key {
	case "ctrl+c":
		m.stop()
		return tea.Quit
	case "esc":
		m.ed, m.note, m.focus = nil, "", fServices
	case "ctrl+s":
		return m.save(false)
	case "ctrl+r":
		return m.save(true)
	case "ctrl+o":
		m.menu = true
	case "shift+tab":
		m.focus = fServices
	case "tab":
		e.area.InsertString("  ")
	case "enter": // новая строка с тем же отступом
		line := strings.Split(e.area.Value(), "\n")[e.area.Line()]
		e.area.InsertString("\n" + line[:len(line)-len(strings.TrimLeft(line, " "))])
		e.area, cmd = e.area.Update(nil)
	default:
		e.area, cmd = e.area.Update(msg)
	}
	return cmd
}

func (m model) editorBox(w, h int) []string {
	e := m.ed
	title := fmt.Sprintf("✎ %s · %s · %d/%d", e.project.Name, filepath.Base(e.file), e.area.Line()+1, e.area.LineCount())
	if e.dirty() {
		title += " ● modified"
	}
	return box(title, strings.Split(e.area.View(), "\n"), -1, 0, w, h, m.focus == fView)
}
