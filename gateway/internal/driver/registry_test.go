package driver

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

type fakeDriver struct {
	id      string
	name    string
	mu      sync.Mutex
	stopped int
}

func (f *fakeDriver) Info() DriverInfo {
	return DriverInfo{ID: f.id, Name: f.name, Protocol: "test", Available: true}
}
func (f *fakeDriver) Start(context.Context) error { return nil }
func (f *fakeDriver) Stop() error {
	f.mu.Lock()
	f.stopped++
	f.mu.Unlock()
	return nil
}
func (f *fakeDriver) NewSession(context.Context, string, map[string]any) (*SessionInitResult, error) {
	return &SessionInitResult{NativeSessionID: "n"}, nil
}
func (f *fakeDriver) LoadSession(context.Context, string, string) (*SessionInitResult, error) {
	return &SessionInitResult{NativeSessionID: "n"}, nil
}
func (f *fakeDriver) Prompt(context.Context, string, string, PromptInput, func(UnifiedEvent)) error {
	return nil
}
func (f *fakeDriver) Cancel(context.Context, string) error { return nil }
func (f *fakeDriver) SetConfigOption(context.Context, string, string, string) (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}
func (f *fakeDriver) RespondPermission(context.Context, string, json.RawMessage, string, bool) error {
	return nil
}

func TestRegistryRegisterGetList(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(&fakeDriver{id: "agy", name: "Agy"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(&fakeDriver{id: "codex", name: "Codex"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(&fakeDriver{id: "agy"}); !errors.Is(err, ErrDuplicateDriver) {
		t.Fatalf("duplicate error = %v", err)
	}
	if err := r.Register(nil); err == nil {
		t.Fatal("nil register expected error")
	}
	if _, ok := r.Get("agy"); !ok {
		t.Fatal("Get(agy) not found")
	}
	if _, ok := r.Get("missing"); ok {
		t.Fatal("Get(missing) unexpectedly found")
	}
	infos := r.List()
	if len(infos) != 2 || infos[0].ID != "agy" || infos[1].ID != "codex" {
		t.Fatalf("List() = %+v", infos)
	}
	if ids := r.IDs(); len(ids) != 2 || ids[0] != "agy" {
		t.Fatalf("IDs() = %v", ids)
	}
	if ids := r.SortedIDs(); ids[0] != "agy" || ids[1] != "codex" {
		t.Fatalf("SortedIDs() = %v", ids)
	}
}

func TestRegistryStopAll(t *testing.T) {
	r := NewRegistry()
	a := &fakeDriver{id: "a"}
	b := &fakeDriver{id: "b"}
	r.MustRegister(a)
	r.MustRegister(b)
	if err := r.StopAll(); err != nil {
		t.Fatalf("StopAll() error = %v", err)
	}
	if a.stopped != 1 || b.stopped != 1 {
		t.Errorf("stopped counts = %d/%d", a.stopped, b.stopped)
	}
}

func TestRegistryConcurrentReads(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&fakeDriver{id: "a"})
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = r.Get("a")
				_ = r.List()
			}
		}()
	}
	wg.Wait()
}
