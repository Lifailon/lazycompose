package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"golang.org/x/term"
)

var actions = []string{"📝 Compose edit", "🔼 Up project", "🔻 Down project", "♻️ Recreate project",
	"🔄 Restart container", "⏹️ Stop container", "🔍 Log filtering", "🐧 Shell container", "🔌 Shell image",
	"🏷️ Inspect", "📊 TOP", "👁️ ENV view", "⚙️ ENV edit", "🐳 Dockerfile edit", "🔨 Build image",
	"📥 Images update", "📦 Image history", "➕ Create project", "🗑️ Delete project"}

var control = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-ln-z]`)

type output struct {
	done atomic.Bool
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.b.Len() > 1<<20 {
		o.b.Next(o.b.Len() / 2)
	}
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// followLogs читает логи потоком до отмены ctx.
func followLogs(ctx context.Context, h *Host, id string, o *output) {
	info, err := h.docker.ContainerInspect(ctx, id)
	if err == nil {
		var r io.ReadCloser
		r, err = h.docker.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true, Tail: "1000"})
		if err == nil {
			defer r.Close()
			if info.Config.Tty {
				_, err = io.Copy(o, r)
			} else {
				_, err = stdcopy.StdCopy(o, o, r)
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(o, err)
	}
}

// show выполняет действие в фоне и выводит результат в правую панель.
func (m *model) show(title string, fn func(context.Context, io.Writer) error) {
	if m.out != nil && !m.out.done.Load() {
		m.note = "a task is still running (esc cancels it)"
		return
	}
	previous, previousTail := m.out, m.out != nil && m.tail()
	m.search, m.query = false, ""
	m.stop()
	ctx, cancel := context.WithCancel(context.Background())
	o := &output{}
	m.out, m.outName, m.cancel, m.scroll, m.note = o, title, cancel, 0, ""
	if previousTail && m.tail() { // логи задач копятся друг за другом
		fmt.Fprintf(o, "%s\n▶ %s\n", previous, title)
	}
	// пока задача идёт, фокус на выводе; после неё Inspect и т.п. остаются для листания
	m.focus, m.follow = fView, m.tail()
	go func() {
		defer o.done.Store(true)
		if err := fn(ctx, o); err != nil && ctx.Err() == nil {
			fmt.Fprintln(o, err)
		}
	}()
}

// cli запускает docker локально или на сервере.
func (h *Host) cli(ctx context.Context, w io.Writer, args ...string) error {
	if h.ssh == nil {
		c := exec.CommandContext(ctx, "docker", args...)
		c.Stdout, c.Stderr, c.WaitDelay = w, w, time.Second
		return c.Run()
	}
	s, err := h.ssh.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()
	defer context.AfterFunc(ctx, func() { s.Close() })()
	s.Stdout, s.Stderr = w, w
	line := "docker"
	for _, a := range args {
		line += " " + quote(a)
	}
	return s.Run("bash -lc " + quote(line))
}

func composeArgs(p Project, args ...string) []string {
	return append([]string{"compose", "-p", p.Name, "-f", p.File}, args...)
}

func (m *model) compose(title string, p Project, args ...string) {
	h := m.host
	m.show(title, func(ctx context.Context, w io.Writer) error { return h.cli(ctx, w, composeArgs(p, args...)...) })
}

// shellTTY соединяет терминал с exec (image == "") или с временным контейнером.
func shellTTY(h *Host, id, image string) error {
	ctx := context.Background()
	cmd := []string{"sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh"}
	var conn io.ReadWriteCloser
	var resize func(container.ResizeOptions) error
	if image == "" {
		e, err := h.docker.ContainerExecCreate(ctx, id, container.ExecOptions{Tty: true, AttachStdin: true, AttachStdout: true, AttachStderr: true, Cmd: cmd})
		if err != nil {
			return err
		}
		a, err := h.docker.ContainerExecAttach(ctx, e.ID, container.ExecAttachOptions{Tty: true})
		if err != nil {
			return err
		}
		conn, resize = a.Conn, func(s container.ResizeOptions) error { return h.docker.ContainerExecResize(ctx, e.ID, s) }
	} else {
		c, err := h.docker.ContainerCreate(ctx, &container.Config{Image: image, Entrypoint: cmd, Tty: true, OpenStdin: true, StdinOnce: true},
			&container.HostConfig{AutoRemove: true}, nil, nil, "")
		if err != nil {
			return err
		}
		a, err := h.docker.ContainerAttach(ctx, c.ID, container.AttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
		if err == nil {
			err = h.docker.ContainerStart(ctx, c.ID, container.StartOptions{})
		}
		if err != nil {
			h.docker.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
			return err
		}
		conn, resize = a.Conn, func(s container.ResizeOptions) error { return h.docker.ContainerResize(ctx, c.ID, s) }
	}
	defer conn.Close()
	if w, ht, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
		resize(container.ResizeOptions{Width: uint(w), Height: uint(ht)})
	}
	state, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	defer term.Restore(int(os.Stdin.Fd()), state)
	stop, err := forwardKeys(conn)
	if err != nil {
		return err
	}
	defer stop()
	_, err = io.Copy(os.Stdout, conn)
	return err
}

func (h *Host) dir(file string) string {
	if h.ssh != nil {
		return path.Dir(file)
	}
	return filepath.Dir(file)
}

func (h *Host) find(dir, part string) string {
	list, _ := h.readDir(dir)
	for _, e := range list {
		if !e.IsDir() && strings.Contains(strings.ToLower(e.Name()), part) {
			return h.join(dir, e.Name())
		}
	}
	return ""
}

func createProject(h *Host) (string, error) {
	name := prompt("New project name:", false)
	if name == "" || strings.ContainsAny(name, `/\.`) {
		return "", nil
	}
	dir := h.join(h.root, name)
	file := h.join(dir, "docker-compose.yml")
	var err error
	if h.ssh != nil {
		if err = h.sftp.MkdirAll(dir); err == nil {
			if _, e := h.sftp.Stat(file); e != nil {
				f, e := h.sftp.Create(file)
				if e != nil {
					return "", e
				}
				f.Close()
			}
		}
	} else if err = os.MkdirAll(dir, 0o755); err == nil {
		var f *os.File
		if f, err = os.OpenFile(file, os.O_CREATE, 0o644); err == nil {
			f.Close()
		}
	}
	if err != nil {
		return "", err
	}
	return file, nil
}

func deleteProject(h *Host, p Project) error {
	dir := h.dir(p.File)
	if prompt("Delete "+p.Name+" with volumes and folder "+dir+"? Type Y:", false) != "Y" {
		return nil
	}
	out := &output{}
	if err := h.cli(context.Background(), out, composeArgs(p, "down", "--volumes", "--remove-orphans")...); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	// удаляем только подпапку каталога проектов
	if !strings.HasPrefix(filepath.ToSlash(dir), strings.TrimRight(filepath.ToSlash(h.root), "/")+"/") {
		return fmt.Errorf("folder %s is outside %s, not removed", dir, h.root)
	}
	if h.ssh != nil {
		return h.sftp.RemoveAll(dir)
	}
	return os.RemoveAll(dir)
}

func (m *model) run(name string) tea.Cmd {
	p, hasProject := m.project()
	s, _ := m.service()
	h := m.host
	_, label, _ := strings.Cut(name, " ")
	done := func(err error) tea.Msg { return doneMsg{err} }
	exe := func(fn func() error) tea.Cmd { return tea.Exec(tty(fn), done) }
	if label == "Create project" {
		return func() tea.Msg {
			file, err := createProject(h)
			if err != nil || file == "" {
				return doneMsg{err}
			}
			return editMsg{h, file}
		}
	}
	needContainer := strings.HasSuffix(label, "container") || label == "TOP" || label == "Inspect" || label == "ENV view" || label == "Log filtering"
	if !hasProject || needContainer && s.ID == "" {
		m.note = "no project or container selected"
		return nil
	}
	switch label {
	case "Compose edit":
		return m.open(h, p.File, p)
	case "ENV edit", "Dockerfile edit":
		file := h.find(h.dir(p.File), strings.ToLower(strings.Fields(label)[0]))
		if file == "" {
			m.note = "file not found"
			return nil
		}
		return m.open(h, file, p)
	case "Up project":
		m.compose(name, p, "up", "-d", "--remove-orphans")
	case "Down project":
		m.compose(name, p, "down", "--remove-orphans")
	case "Recreate project":
		m.compose(name, p, "up", "-d", "--force-recreate", "--remove-orphans")
	case "Build image":
		m.compose(name, p, "up", "-d", "--build", s.Service)
	case "Images update":
		m.compose(name, p, "pull")
	case "Restart container", "Stop container":
		action := strings.ToLower(strings.Fields(label)[0])
		m.show(name, func(ctx context.Context, w io.Writer) error {
			fmt.Fprintf(w, "%s: %s…\n", s.Name, action)
			err := act(ctx, h.docker, action, []Cont{s})
			if err == nil {
				fmt.Fprintf(w, "%s: %s ok\n", s.Name, action)
			}
			return err
		})
	case "Log filtering":
		m.dismiss() // Log filtering всегда ищет по логам
		m.startSearch()
	case "Shell container":
		return exe(func() error { return shellTTY(h, s.ID, "") })
	case "Shell image":
		return exe(func() error { return shellTTY(h, "", s.Image) })
	case "Delete project":
		return func() tea.Msg { return doneMsg{deleteProject(h, p)} }
	case "TOP":
		m.show(name, func(ctx context.Context, w io.Writer) error {
			top, err := h.docker.ContainerTop(ctx, s.ID, nil)
			for _, row := range table(append([][]string{top.Titles}, top.Processes...)) {
				fmt.Fprintln(w, row)
			}
			return err
		})
	case "Inspect", "ENV view":
		m.show(name, func(ctx context.Context, w io.Writer) error {
			info, raw, err := h.docker.ContainerInspectWithRaw(ctx, s.ID, false)
			if err != nil {
				return err
			}
			if label == "ENV view" {
				fmt.Fprintln(w, strings.Join(info.Config.Env, "\n"))
				return nil
			}
			var b bytes.Buffer
			err = json.Indent(&b, raw, "", "  ")
			w.Write(b.Bytes())
			return err
		})
	case "Image history":
		m.show(name, func(ctx context.Context, w io.Writer) error {
			list, err := h.docker.ImageHistory(ctx, s.Image)
			for _, l := range list {
				fmt.Fprintf(w, "%10s  %s\n", size(uint64(l.Size)), l.CreatedBy)
			}
			return err
		})
	}
	return nil
}
