package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"gopkg.in/yaml.v3"
)

const label = "com.docker.compose."

type Cont struct {
	ID, Name, Service, Image, State, Status, Ports, Project, Files string
}

type Project struct {
	Name, File string
	Conts      []Cont
}

func containers(ctx context.Context, d *client.Client) ([]Cont, error) {
	list, err := d.ContainerList(ctx, container.ListOptions{All: true})
	var out []Cont
	for _, c := range list {
		if c.Labels[label+"project"] == "" {
			continue
		}
		var ports []string
		for _, p := range c.Ports {
			if p.PublicPort > 0 {
				ports = append(ports, fmt.Sprintf("%d->%d/%s", p.PublicPort, p.PrivatePort, p.Type))
			}
		}
		out = append(out, Cont{c.ID, strings.TrimPrefix(c.Names[0], "/"), c.Labels[label+"service"],
			c.Image, c.State, c.Status, strings.Join(ports, ", "),
			c.Labels[label+"project"], c.Labels[label+"project.config_files"]})
	}
	slices.SortFunc(out, func(a, b Cont) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// projects: compose-файлы хоста плюс проекты, известные Docker.
func (h *Host) projects(depth int, all []Cont) (out []Project) {
	used := map[string]bool{}
	var walk func(dir string, level int)
	walk = func(dir string, level int) {
		entries, _ := h.readDir(dir) // недоступные каталоги пропускаем
		for _, e := range entries {
			file := h.join(dir, e.Name())
			if e.IsDir() {
				if level < depth {
					walk(file, level+1)
				}
				continue
			}
			if ok, _ := filepath.Match("*compose.y*ml", e.Name()); !ok || !e.Mode().IsRegular() {
				continue
			}
			p := Project{Name: filepath.Base(filepath.Dir(file)), File: file}
			for _, c := range all {
				if slices.Contains(strings.Split(c.Files, ","), file) {
					p.Name, p.Conts = c.Project, append(p.Conts, c)
					used[c.Project] = true
				}
			}
			out = append(out, p)
		}
	}
	walk(h.root, 1)
	extra := map[string]int{}
	for _, c := range all {
		if used[c.Project] {
			continue
		}
		i, ok := extra[c.Project]
		if !ok {
			i = len(out)
			extra[c.Project] = i
			file, _, _ := strings.Cut(c.Files, ",")
			out = append(out, Project{Name: c.Project, File: file})
		}
		out[i].Conts = append(out[i].Conts, c)
	}
	return out
}

// declared возвращает сервисы из файла, когда контейнеров ещё нет.
func (h *Host) declared(p Project) (out []Cont) {
	var f struct {
		Services map[string]struct {
			Image string `yaml:"image"`
			Name  string `yaml:"container_name"`
		} `yaml:"services"`
	}
	data, err := h.readFile(p.File)
	if err == nil {
		err = yaml.Unmarshal(data, &f)
	}
	if err != nil {
		return []Cont{{State: "down", Status: err.Error()}}
	}
	for svc, s := range f.Services {
		out = append(out, Cont{Name: s.Name, Service: svc, Image: s.Image, State: "down"})
	}
	slices.SortFunc(out, func(a, b Cont) int { return strings.Compare(a.Service, b.Service) })
	return out
}

func size(n uint64) string {
	f, i := float64(n), 0
	for ; f >= 1024 && i < 4; i++ {
		f /= 1024
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + []string{"B", "KiB", "MiB", "GiB", "TiB"}[i]
}

// stats возвращает ячейки строки (без AVG) и загрузку CPU.
func stats(ctx context.Context, d *client.Client, c Cont) ([]string, float64) {
	var s container.StatsResponse
	r, err := d.ContainerStats(ctx, c.ID, false)
	if err == nil {
		err = json.NewDecoder(r.Body).Decode(&s)
		r.Body.Close()
	}
	if err != nil {
		return []string{c.Name, "--", "--", "--", "--", "--", "--"}, 0
	}
	cpu := 0.0
	used := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
	system := float64(s.CPUStats.SystemUsage) - float64(s.PreCPUStats.SystemUsage)
	if used > 0 && system > 0 {
		cpu = used / system * float64(s.CPUStats.OnlineCPUs) * 100
	}
	mem := s.MemoryStats.Usage - min(s.MemoryStats.Usage, s.MemoryStats.Stats["inactive_file"])
	var rx, tx, read, write uint64
	for _, n := range s.Networks {
		rx, tx = rx+n.RxBytes, tx+n.TxBytes
	}
	for _, b := range s.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(b.Op) {
		case "read":
			read += b.Value
		case "write":
			write += b.Value
		}
	}
	return []string{c.Name, fmt.Sprintf("%.2f%%", cpu),
		fmt.Sprintf("%.2f%%", float64(mem)/float64(max(s.MemoryStats.Limit, 1))*100),
		size(mem) + " / " + size(s.MemoryStats.Limit), size(rx) + " / " + size(tx),
		size(read) + " / " + size(write), fmt.Sprint(s.PidsStats.Current)}, cpu
}

// act выполняет встроенное действие через Docker API.
func act(ctx context.Context, d *client.Client, action string, targets []Cont) error {
	if len(targets) == 0 {
		return fmt.Errorf("no containers created")
	}
	for _, c := range targets {
		var err error
		switch action {
		case "start":
			err = d.ContainerStart(ctx, c.ID, container.StartOptions{})
		case "stop":
			err = d.ContainerStop(ctx, c.ID, container.StopOptions{})
		case "restart":
			err = d.ContainerRestart(ctx, c.ID, container.StopOptions{})
		default:
			err = fmt.Errorf("unknown action %q", action)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
