// Package plugin wires statically linked Go components in dependency order.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Plugin captures configuration in closures. Hooks are optional. Start must
// clean up its own partial failure. Stop should honor the caller's deadline.
// Hooks may use other components directly but must not re-enter their App.
type Plugin struct {
	Name               string
	Requires           []string
	Start, Stop, Check func(context.Context) error
}

// App serializes lifecycle operations. Its zero value is ready to use.
type App struct {
	mu      sync.Mutex
	plugins []Plugin
	active  []Plugin
	running bool
}

// Use registers a component before startup. Dependencies may be added later.
func (a *App) Use(p Plugin) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("plugin: app already running")
	}
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("plugin: empty name")
	}
	for _, other := range a.plugins {
		if p.Name == other.Name {
			return fmt.Errorf("plugin: duplicate %q", p.Name)
		}
	}
	p.Requires = append([]string(nil), p.Requires...)
	a.plugins = append(a.plugins, p)
	return nil
}

func order(all []Plugin) ([]Plugin, error) {
	byName := make(map[string]Plugin, len(all))
	for _, p := range all {
		byName[p.Name] = p
	}
	var out []Plugin
	seen := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if done, ok := seen[name]; ok {
			if !done {
				return fmt.Errorf("plugin: dependency cycle at %q", name)
			}
			return nil
		}
		p, ok := byName[name]
		if !ok {
			return fmt.Errorf("plugin: missing dependency %q", name)
		}
		seen[name] = false
		for _, dep := range p.Requires {
			if err := visit(dep); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		seen[name] = true
		out = append(out, p)
		return nil
	}
	for _, p := range all {
		if err := visit(p.Name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Start validates the entire graph first. On error it unwinds successful
// starts with a fresh 30 second deadline, even when startup was canceled.
func (a *App) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("plugin: app already running")
	}
	sorted, err := order(a.plugins)
	if err != nil {
		return err
	}
	rollback := func(err error) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return errors.Join(err, a.stop(cleanup))
	}
	for _, p := range sorted {
		if err = ctx.Err(); err == nil && p.Start != nil {
			err = p.Start(ctx)
		}
		if err != nil {
			return rollback(fmt.Errorf("start %s: %w", p.Name, err))
		}
		a.active = append(a.active, p)
	}
	if err := ctx.Err(); err != nil {
		return rollback(err)
	}
	a.running = true
	return nil
}

// Check runs every active health check and reports all failures by name.
func (a *App) Check(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		return errors.New("plugin: app not running")
	}
	var errs []error
	for _, p := range a.active {
		if p.Check != nil {
			if err := p.Check(ctx); err != nil {
				errs = append(errs, fmt.Errorf("check %s: %w", p.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Stop attempts every hook in reverse startup order. Repeated stops are safe.
func (a *App) Stop(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stop(ctx)
}

func (a *App) stop(ctx context.Context) error {
	var errs []error
	for i := len(a.active) - 1; i >= 0; i-- {
		p := a.active[i]
		if p.Stop != nil {
			if err := p.Stop(ctx); err != nil {
				errs = append(errs, fmt.Errorf("stop %s: %w", p.Name, err))
			}
		}
	}
	a.active = nil
	a.running = false
	return errors.Join(errs...)
}

// Background runs a long-lived function until Stop cancels its context.
// A timed-out shutdown prevents restart until the previous run exits.
// Use each returned plugin with one App.
func Background(name string, run func(context.Context), requires ...string) Plugin {
	var stop context.CancelFunc
	var done chan struct{}
	return Plugin{Name: name, Requires: requires,
		Start: func(ctx context.Context) error {
			if run == nil {
				return errors.New("plugin: missing background function")
			}
			if done != nil {
				select {
				case <-done:
				default:
					return errors.New("plugin: previous run still stopping")
				}
			}
			worker, cancel := context.WithCancel(context.WithoutCancel(ctx))
			stop = cancel
			done = make(chan struct{})
			go func(ch chan struct{}) { defer close(ch); run(worker) }(done)
			return nil
		},
		Check: func(context.Context) error {
			select {
			case <-done:
				return errors.New("plugin: background task exited")
			default:
				return nil
			}
		},
		Stop: func(ctx context.Context) error {
			stop()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
}
