// Package metrics writes the Prometheus text format for the bridge's few metrics, without a client library.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
)

type kind int

const (
	counter kind = iota
	gauge
	histogram
)

type family struct {
	name, help string
	kind       kind
	labels     []string
	buckets    []float64
	values     map[string]*series
	fn         func() float64 // a gauge read when scraped
}

type series struct {
	labels []string
	value  float64
	counts []uint64
	sum    float64
	count  uint64
}

// Registry holds the metrics.
type Registry struct {
	mu   sync.Mutex
	fams []*family
}

// New makes an empty registry.
func New() *Registry { return &Registry{} }

func (r *Registry) add(f *family) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.values = map[string]*series{}
	r.fams = append(r.fams, f)
	return f
}

// Vec is a metric with labels.
type Vec struct {
	r *Registry
	f *family
}

// Counter makes a counter.
func (r *Registry) Counter(name, help string, labels ...string) *Vec {
	return &Vec{r, r.add(&family{name: name, help: help, kind: counter, labels: labels})}
}

// Gauge makes a gauge.
func (r *Registry) Gauge(name, help string, labels ...string) *Vec {
	return &Vec{r, r.add(&family{name: name, help: help, kind: gauge, labels: labels})}
}

// GaugeFunc makes a gauge read when scraped.
func (r *Registry) GaugeFunc(name, help string, fn func() float64) {
	r.add(&family{name: name, help: help, kind: gauge, fn: fn})
}

// Histogram makes a histogram with the given upper bounds.
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Vec {
	return &Vec{r, r.add(&family{name: name, help: help, kind: histogram, labels: labels, buckets: buckets})}
}

func (v *Vec) get(lv []string) *series {
	if len(lv) != len(v.f.labels) {
		panic(fmt.Sprintf("metrics: %s takes %d labels, got %d", v.f.name, len(v.f.labels), len(lv)))
	}
	k := strings.Join(lv, "\xff")
	s := v.f.values[k]
	if s == nil {
		s = &series{labels: append([]string(nil), lv...)}
		if v.f.kind == histogram {
			s.counts = make([]uint64, len(v.f.buckets))
		}
		v.f.values[k] = s
	}
	return s
}

// Init makes the series for each label set exist at zero, so that increase() and rate() also count
// the first event after a start: Prometheus cannot see a series grow from a value it never scraped.
func (v *Vec) Init(sets ...[]string) {
	v.r.mu.Lock()
	for _, lv := range sets {
		v.get(lv)
	}
	v.r.mu.Unlock()
}

// Inc adds one.
func (v *Vec) Inc(lv ...string) { v.Add(1, lv...) }

// Add adds n.
func (v *Vec) Add(n float64, lv ...string) {
	v.r.mu.Lock()
	v.get(lv).value += n
	v.r.mu.Unlock()
}

// Set sets a gauge.
func (v *Vec) Set(n float64, lv ...string) {
	v.r.mu.Lock()
	v.get(lv).value = n
	v.r.mu.Unlock()
}

// Observe records a histogram sample.
func (v *Vec) Observe(x float64, lv ...string) {
	v.r.mu.Lock()
	s := v.get(lv)
	for i, b := range v.f.buckets {
		if x <= b {
			s.counts[i]++
		}
	}
	s.sum += x
	s.count++
	v.r.mu.Unlock()
}

// Write writes every metric in the text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	fams := append([]*family(nil), r.fams...)
	r.mu.Unlock()
	for _, f := range fams {
		if f.fn != nil {
			v := f.fn()
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", f.name, f.help, f.name, f.name, num(v))
			continue
		}
		r.mu.Lock()
		typ := map[kind]string{counter: "counter", gauge: "gauge", histogram: "histogram"}[f.kind]
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, typ)
		keys := make([]string, 0, len(f.values))
		for k := range f.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := f.values[k]
			if f.kind != histogram {
				fmt.Fprintf(w, "%s%s %s\n", f.name, labels(f.labels, s.labels, "", ""), num(s.value))
				continue
			}
			for i, b := range f.buckets {
				fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labels(f.labels, s.labels, "le", num(b)), s.counts[i])
			}
			fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labels(f.labels, s.labels, "le", "+Inf"), s.count)
			fmt.Fprintf(w, "%s_sum%s %s\n", f.name, labels(f.labels, s.labels, "", ""), num(s.sum))
			fmt.Fprintf(w, "%s_count%s %d\n", f.name, labels(f.labels, s.labels, "", ""), s.count)
		}
		r.mu.Unlock()
	}
}

func labels(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	parts := make([]string, 0, len(names)+1)
	for i, n := range names {
		parts = append(parts, n+`="`+esc(values[i])+`"`)
	}
	if extraName != "" {
		parts = append(parts, extraName+`="`+extraValue+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func num(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "+Inf"
	case math.IsInf(f, -1):
		return "-Inf"
	case math.IsNaN(f):
		return "NaN"
	}
	return fmt.Sprintf("%g", f)
}
