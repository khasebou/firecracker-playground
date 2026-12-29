package vm

import "sync"

// Registry is a mutex-protected map of live VMs, keyed by ID.
type Registry struct {
	mu  sync.Mutex
	vms map[string]*VM
}

func NewRegistry() *Registry {
	return &Registry{vms: make(map[string]*VM)}
}

func (r *Registry) Add(v *VM) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vms[v.ID] = v
}

func (r *Registry) Remove(id string) (*VM, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.vms[id]
	if ok {
		delete(r.vms, id)
	}
	return v, ok
}

func (r *Registry) Get(id string) (*VM, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.vms[id]
	return v, ok
}

// List returns a snapshot slice; safe to range over without holding the lock.
func (r *Registry) List() []*VM {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*VM, 0, len(r.vms))
	for _, v := range r.vms {
		out = append(out, v)
	}
	return out
}
