package integrations

import (
	"context"
	"sort"
	"sync"
)

type Card struct {
	Key      string    `json:"key,omitempty"`
	Label    string    `json:"label"`
	Value    string    `json:"value"`
	Unit     string    `json:"unit,omitempty"`
	Hint     string    `json:"hint,omitempty"`
	Delta    string    `json:"delta,omitempty"`
	DeltaDir string    `json:"deltaDir,omitempty"`
	Group    string    `json:"group,omitempty"`
	Series   []float64 `json:"series,omitempty"`
}

type ListItem struct {
	Label  string    `json:"label"`
	Value  string    `json:"value"`
	Hint   string    `json:"hint,omitempty"`
	Series []float64 `json:"series,omitempty"`
}

type List struct {
	Key   string     `json:"key,omitempty"`
	Title string     `json:"title"`
	Items []ListItem `json:"items"`
}

type Summary struct {
	Provider   string `json:"provider"`
	Title      string `json:"title"`
	Configured bool   `json:"configured"`
	Cards      []Card `json:"cards,omitempty"`
	Lists      []List `json:"lists,omitempty"`
	Error      string `json:"error,omitempty"`
}

type Creds struct {
	Token string
	Extra string
}

type Provider interface {
	ID() string
	Title() string
	Summary(ctx context.Context, creds Creds) (Summary, error)
}

type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]Provider)}
}

func (r *Registry) Register(p Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.ID()] = p
}

func (r *Registry) Get(id string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

func (r *Registry) Providers() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

func (r *Registry) Summaries(ctx context.Context, creds map[string]Creds) []Summary {
	providers := r.Providers()
	out := make([]Summary, 0, len(providers))
	for _, p := range providers {
		s, err := p.Summary(ctx, creds[p.ID()])
		if err != nil {
			s.Provider = p.ID()
			s.Title = p.Title()
			s.Configured = true
			s.Cards = nil
			s.Lists = nil
			s.Error = err.Error()
		}
		out = append(out, s)
	}
	return out
}

var defaultRegistry = NewRegistry()

func Register(p Provider) { defaultRegistry.Register(p) }

func Default() *Registry { return defaultRegistry }
