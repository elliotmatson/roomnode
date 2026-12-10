package main

import (
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/store"
)

// publicer is implemented by sections (the add-ons) whose Get returns secrets
// so they can be persisted, and whose Public masks them.
type publicer interface{ Public() any }

// masked adapts such a section to the store's convention: Get is what the
// dashboard, API and orchestrator see (secrets masked), Persist is what goes
// to the 0600 config file.
type masked struct {
	config.Section
	pub publicer
}

var _ store.Persister = masked{}

func (m masked) Get() any     { return m.pub.Public() }
func (m masked) Persist() any { return m.Section.Get() }

func (m masked) Fields() []config.Field {
	if s, ok := m.Section.(config.Schema); ok {
		return s.Fields()
	}
	return nil
}

// Summary passes on the add-on's one-line description.
func (m masked) Summary() string {
	if s, ok := m.Section.(interface{ Summary() string }); ok {
		return s.Summary()
	}
	return ""
}

// maskSecrets wraps every section that has a Public view.
func maskSecrets(secs []config.Section) []config.Section {
	out := make([]config.Section, len(secs))
	for i, s := range secs {
		if p, ok := s.(publicer); ok {
			out[i] = masked{Section: s, pub: p}
		} else {
			out[i] = s
		}
	}
	return out
}
