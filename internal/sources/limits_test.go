package sources

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNDINameLimits(t *testing.T) {
	m := NewManager(nil)
	names := []string{"CAM1 (Studio)", "-rf", "--help", "", strings.Repeat("x", MaxNameLen+1), "bad\nname", "ok"}
	for i := 0; i < MaxNDISources+20; i++ {
		names = append(names, fmt.Sprintf("SRC%03d", i))
	}
	m.SetNDISources(names)
	n := 0
	for _, s := range m.List() {
		if s.Kind != KindNDI {
			continue
		}
		n++
		if !ValidNDIName(s.Name) {
			t.Errorf("kept %q", s.Name)
		}
	}
	if n != MaxNDISources {
		t.Fatalf("%d NDI sources kept, want %d", n, MaxNDISources)
	}
}

type slowSwitcher struct{ in chan struct{} }

func (s slowSwitcher) Show(Source) error { close(s.in); time.Sleep(200 * time.Millisecond); return nil }
func (s slowSwitcher) Restart() error    { return nil }

// Status and List answer while a switch is in progress.
func TestSelectDoesNotBlockReaders(t *testing.T) {
	sw := slowSwitcher{in: make(chan struct{})}
	m := NewManager(sw)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); m.Select("Web") }()
	<-sw.in
	start := time.Now()
	m.Status()
	m.List()
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("readers waited for Show")
	}
	wg.Wait()
	if m.Status().Current != "Web" {
		t.Fatal("selection not recorded")
	}
}
