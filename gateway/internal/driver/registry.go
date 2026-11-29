package driver

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ErrDuplicateDriver is returned by Register for an existing id.
var ErrDuplicateDriver = errors.New("driver: duplicate driver id")

// Registry is a concurrency-safe driver registry. Registration order is
// preserved for stable API output.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]AgentDriver
	order   []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]AgentDriver)}
}

// Register adds a driver, rejecting duplicates and nil drivers.
func (r *Registry) Register(d AgentDriver) error {
	if d == nil {
		return errors.New("driver: cannot register nil driver")
	}
	info := d.Info()
	if info.ID == "" {
		return errors.New("driver: driver info id must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = make(map[string]AgentDriver)
	}
	if _, exists := r.drivers[info.ID]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateDriver, info.ID)
	}
	r.drivers[info.ID] = d
	r.order = append(r.order, info.ID)
	return nil
}

// MustRegister panics on registration failure; intended for main/tests.
func (r *Registry) MustRegister(d AgentDriver) {
	if err := r.Register(d); err != nil {
		panic(err)
	}
}

// Get returns the driver with the given id.
func (r *Registry) Get(id string) (AgentDriver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[id]
	return d, ok
}

// List returns DriverInfo for every registered driver in registration order.
func (r *Registry) List() []DriverInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DriverInfo, 0, len(r.order))
	for _, id := range r.order {
		if d, ok := r.drivers[id]; ok {
			out = append(out, d.Info())
		}
	}
	return out
}

// IDs returns registered driver ids in registration order.
func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// SortedIDs returns registered ids alphabetically (useful for diagnostics).
func (r *Registry) SortedIDs() []string {
	ids := r.IDs()
	sort.Strings(ids)
	return ids
}

// StopAll stops every driver, returning a joined error.
func (r *Registry) StopAll() error {
	r.mu.RLock()
	drivers := make([]AgentDriver, 0, len(r.order))
	for _, id := range r.order {
		if d, ok := r.drivers[id]; ok {
			drivers = append(drivers, d)
		}
	}
	r.mu.RUnlock()

	var errs []error
	for _, d := range drivers {
		if err := d.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Info().ID, err))
		}
	}
	return errors.Join(errs...)
}
