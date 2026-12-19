// Package progress carries transient mutation progress events from the
// reconciliation engine and native adapters to a terminal renderer.
package progress

import (
	"context"

	"frmnt/internal/model"
)

// Event describes either the start of a package operation, a completed
// operation, or a single line of native command output.
type Event struct {
	Action string
	ID     model.ID
	Index  int
	Total  int
	Line   string
	Done   bool
}

// Observer receives progress events on the goroutine executing the mutation.
type Observer func(Event)

type contextKey struct{}

// WithObserver attaches an observer to ctx. A nil observer is ignored.
func WithObserver(ctx context.Context, observer Observer) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, observer)
}

// HasObserver reports whether ctx carries a progress observer.
func HasObserver(ctx context.Context) bool {
	_, ok := ctx.Value(contextKey{}).(Observer)
	return ok
}

// Emit sends an event to the observer attached to ctx, if any.
func Emit(ctx context.Context, event Event) {
	if observer, ok := ctx.Value(contextKey{}).(Observer); ok && observer != nil {
		observer(event)
	}
}

// Line reports one native command output line.
func Line(ctx context.Context, line string) {
	Emit(ctx, Event{Line: line})
}
