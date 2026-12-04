// Package process manages agy child processes and their platform-specific terminal setup.
package process

import (
	"os/exec"
	"sync"
)

// Registry tracks child processes for plugin shutdown. Its zero value is ready to use.
type Registry struct {
	mu   sync.Mutex
	cmds map[*exec.Cmd]struct{}
}

func (r *Registry) Add(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.mu.Lock()
	if r.cmds == nil {
		r.cmds = make(map[*exec.Cmd]struct{})
	}
	r.cmds[cmd] = struct{}{}
	r.mu.Unlock()
}

func (r *Registry) Remove(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.mu.Lock()
	delete(r.cmds, cmd)
	r.mu.Unlock()
}

func (r *Registry) KillAll() {
	r.mu.Lock()
	cmds := make([]*exec.Cmd, 0, len(r.cmds))
	for cmd := range r.cmds {
		cmds = append(cmds, cmd)
	}
	r.mu.Unlock()
	for _, cmd := range cmds {
		KillTree(cmd)
	}
}

// Children tracks the plugin's print, discovery, usage and login subprocesses for shutdown.
var Children Registry
