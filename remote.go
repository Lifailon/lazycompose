package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/client"
	"github.com/kevinburke/ssh_config"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

const timeout = 10 * time.Second

// Host: локальная машина (ssh == nil) или сервер.
type Host struct {
	name, root string
	docker     *client.Client
	ssh        *ssh.Client
	sftp       *sftp.Client
}

func localHost() (*Host, error) {
	d, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	root, _ := filepath.Abs(env("COMPOSE_PATH", "/docker"))
	return &Host{name: "local", root: root, docker: d}, err
}

func (h *Host) join(dir, name string) string {
	if h.ssh != nil {
		return path.Join(dir, name)
	}
	return filepath.Join(dir, name)
}

func (h *Host) readDir(dir string) (out []fs.FileInfo, err error) {
	if h.ssh != nil {
		out, err = h.sftp.ReadDir(dir)
	} else {
		var entries []os.DirEntry
		entries, err = os.ReadDir(dir)
		for _, e := range entries {
			if info, e2 := e.Info(); e2 == nil {
				out = append(out, info)
			}
		}
	}
	slices.SortFunc(out, func(a, b fs.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	return out, err
}

func (h *Host) readFile(name string) ([]byte, error) {
	if h.ssh == nil {
		return os.ReadFile(name)
	}
	f, err := h.sftp.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (h *Host) close() {
	h.docker.Close()
	if h.ssh != nil {
		h.sftp.Close()
		h.ssh.Close()
	}
}

func home(p string) string {
	dir, _ := os.UserHomeDir()
	return filepath.Join(dir, p)
}

func sshConfig() *ssh_config.Config {
	f, err := os.Open(home(".ssh/config"))
	if err != nil {
		return &ssh_config.Config{}
	}
	defer f.Close()
	cfg, err := ssh_config.Decode(f)
	if err != nil {
		return &ssh_config.Config{}
	}
	return cfg
}

// sshHosts возвращает имена из ~/.ssh/config и адреса из known_hosts.
func sshHosts() (out []string) {
	for _, h := range sshConfig().Hosts {
		for _, p := range h.Patterns {
			if s := p.String(); !strings.ContainsAny(s, "*?!") {
				out = append(out, s)
			}
		}
	}
	// в known_hosts нет имён пользователей; хешированные строки прочитать нельзя
	data, _ := os.ReadFile(home(".ssh/known_hosts"))
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.ContainsAny(f[0][:1], "#@|") {
			continue
		}
		name, _, _ := strings.Cut(f[0], ",")
		name = strings.NewReplacer("[", "", "]", "").Replace(name)
		if name != "github.com" && name != "gitlab.com" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func option(cfg *ssh_config.Config, alias, key, def string) string {
	if v, _ := cfg.Get(alias, key); v != "" {
		return v
	}
	return def
}

// prompt задаёт вопрос внутри интерфейса; вызывать только из фоновой команды.
func prompt(question string, hidden bool) string {
	reply := make(chan string, 1)
	program.Send(promptMsg{question, hidden, reply})
	return <-reply
}

func secret(question string) (string, error) {
	if v := prompt(question, true); v != "" {
		return v, nil
	}
	return "", errors.New("cancelled")
}

func signers(files []string) (out []ssh.Signer, err error) {
	if conn, e := net.Dial("unix", os.Getenv("SSH_AUTH_SOCK")); e == nil {
		out, _ = agent.NewClient(conn).Signers()
	}
	for _, f := range files {
		if rest, ok := strings.CutPrefix(f, "~/"); ok {
			f = home(rest)
		}
		key, e := os.ReadFile(f)
		if e != nil {
			continue
		}
		s, e := ssh.ParsePrivateKey(key)
		var locked *ssh.PassphraseMissingError
		if errors.As(e, &locked) {
			pass, _ := secret("Passphrase for " + f + ": ")
			s, e = ssh.ParsePrivateKeyWithPassphrase(key, []byte(pass))
		}
		if e == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

// hostKeys проверяет ключ сервера по known_hosts, как это делает ssh.
func hostKeys(addr string) (ssh.HostKeyCallback, []string, error) {
	file := home(".ssh/known_hosts")
	os.MkdirAll(filepath.Dir(file), 0o700)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	f.Close()
	check, err := knownhosts.New(file)
	if err != nil {
		return nil, nil, err
	}
	// запрашиваем у сервера те типы ключей, которые уже записаны
	var algos []string
	var known *knownhosts.KeyError
	dummy, _ := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if errors.As(check(addr, &net.TCPAddr{IP: net.IPv4zero}, dummy), &known) {
		for _, k := range known.Want {
			if t := k.Key.Type(); t == ssh.KeyAlgoRSA {
				algos = append(algos, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, t)
			} else {
				algos = append(algos, t)
			}
		}
	}
	return func(name string, remote net.Addr, key ssh.PublicKey) error {
		err := check(name, remote, key)
		var ke *knownhosts.KeyError
		if !errors.As(err, &ke) || len(ke.Want) > 0 {
			return err // ключ известен, изменён или отозван
		}
		if prompt(fmt.Sprintf("Unknown host %s\n%s\nTrust it? Type yes:", name, ssh.FingerprintSHA256(key)), false) != "yes" {
			return err
		}
		f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintf(f, "\n%s\n", knownhosts.Line([]string{name}, key))
		return err
	}, algos, nil
}

func dialSSH(cfg *ssh_config.Config, alias string, hops int) (*ssh.Client, error) {
	// alias может быть записан как [user@]host[:port]
	login, port := env("USER", os.Getenv("USERNAME")), "22"
	if i := strings.LastIndex(alias, "@"); i >= 0 {
		login, alias = alias[:i], alias[i+1:]
	} else {
		login = option(cfg, alias, "User", login)
	}
	if h, p, e := net.SplitHostPort(alias); e == nil {
		alias, port = h, p
	}
	name := strings.ReplaceAll(option(cfg, alias, "HostName", alias), "%h", alias)
	addr := net.JoinHostPort(name, option(cfg, alias, "Port", port))
	user := login
	files, _ := cfg.GetAll(alias, "IdentityFile")
	files = append(files, "~/.ssh/id_ed25519", "~/.ssh/id_ecdsa", "~/.ssh/id_rsa")
	check, algos, err := hostKeys(addr)
	if err != nil {
		return nil, err
	}
	conf := &ssh.ClientConfig{
		User: user, HostKeyCallback: check, HostKeyAlgorithms: algos,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeysCallback(func() ([]ssh.Signer, error) { return signers(files) }),
			ssh.PasswordCallback(func() (string, error) { return secret("Password for " + user + "@" + name + ": ") }),
		},
	}
	var conn net.Conn
	if jump := option(cfg, alias, "ProxyJump", "none"); jump != "none" && hops < 3 {
		via, e := dialSSH(cfg, jump, hops+1)
		if e != nil {
			return nil, e
		}
		conn, err = via.Dial("tcp", addr)
	} else {
		conn, err = net.DialTimeout("tcp", addr, timeout)
	}
	if err != nil {
		return nil, err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, conf)
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func connect(alias string) (*Host, error) {
	sc, err := dialSSH(sshConfig(), alias, 0)
	if err != nil {
		return nil, err
	}
	files, err := sftp.NewClient(sc)
	if err != nil {
		sc.Close()
		return nil, err
	}
	socket := env("LAZYCOMPOSE_SOCKET", "/var/run/docker.sock")
	d, err := client.NewClientWithOpts(client.WithHost("tcp://remote:2375"),
		client.WithDialContext(func(context.Context, string, string) (net.Conn, error) { return sc.Dial("unix", socket) }),
		client.WithAPIVersionNegotiation())
	if err != nil {
		sc.Close()
		return nil, err
	}
	return &Host{name: alias, root: env("COMPOSE_REMOTE_PATH", "/docker"), docker: d, ssh: sc, sftp: files}, nil
}

// tty запускает функцию, пока TUI отдал ей терминал.
type tty func() error

func (t tty) Run() error        { return t() }
func (tty) SetStdin(io.Reader)  {}
func (tty) SetStdout(io.Writer) {}
func (tty) SetStderr(io.Writer) {}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

