// Package logx provides the process logger whose level and format can be
// changed while running (card ST3 node settings log.level/log.format).
package logx

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Switch owns the root handler. Loggers derived from Logger (With,
// WithGroup) follow every Set.
type Switch struct {
	w     io.Writer
	level slog.LevelVar
	gen   atomic.Uint64
	mu    sync.Mutex
	base  atomic.Pointer[baseHandler]
	// fileLevel/fileFormat are the configuration file's values (Reset).
	fileLevel, fileFormat string
}

type baseHandler struct {
	h      slog.Handler
	format string
	gen    uint64
}

// New returns a switch writing to w with the file's level and format.
func New(w io.Writer, level, format string) *Switch {
	s := &Switch{w: w, fileLevel: level, fileFormat: format}
	s.Set(level, format)
	return s
}

// Set changes level ("debug", "info", "warn", "error") and format
// ("text", "json"); empty values keep the file's.
func (s *Switch) Set(level, format string) {
	if level == "" {
		level = s.fileLevel
	}
	if format == "" {
		format = s.fileFormat
	}
	var lv slog.Level
	_ = lv.UnmarshalText([]byte(level))
	s.level.Set(lv)
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.base.Load(); b != nil && b.format == format {
		return
	}
	opts := &slog.HandlerOptions{Level: &s.level}
	var h slog.Handler = slog.NewTextHandler(s.w, opts)
	if format == "json" {
		h = slog.NewJSONHandler(s.w, opts)
	}
	s.base.Store(&baseHandler{h: h, format: format, gen: s.gen.Add(1)})
}

// Current returns the level and format in use.
func (s *Switch) Current() (string, string) {
	f := s.fileFormat
	if b := s.base.Load(); b != nil {
		f = b.format
	}
	lv := s.level.Level()
	t, _ := lv.MarshalText()
	return string(t), f
}

// Logger returns a logger following the switch.
func (s *Switch) Logger() *slog.Logger { return slog.New(&handler{s: s}) }

// op is a WithAttrs or WithGroup applied on top of the base handler.
type op struct {
	attrs []slog.Attr
	group string
}

type handler struct {
	s   *Switch
	ops []op
	// built caches the base with ops applied for one generation.
	built atomic.Pointer[builtHandler]
}

type builtHandler struct {
	gen uint64
	h   slog.Handler
}

func (h *handler) current() slog.Handler {
	b := h.s.base.Load()
	if c := h.built.Load(); c != nil && c.gen == b.gen {
		return c.h
	}
	out := b.h
	for _, o := range h.ops {
		if o.group != "" {
			out = out.WithGroup(o.group)
		} else {
			out = out.WithAttrs(o.attrs)
		}
	}
	h.built.Store(&builtHandler{gen: b.gen, h: out})
	return out
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.s.level.Level() }

func (h *handler) Handle(ctx context.Context, r slog.Record) error { return h.current().Handle(ctx, r) }

func (h *handler) with(o op) *handler {
	ops := make([]op, len(h.ops), len(h.ops)+1)
	copy(ops, h.ops)
	return &handler{s: h.s, ops: append(ops, o)}
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return h.with(op{attrs: attrs})
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h.with(op{group: name})
}
