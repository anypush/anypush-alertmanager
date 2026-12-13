package picture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
)

// Split takes a rule's expression apart at its top-level comparison: "rate(x[5m]) > 1" gives "rate(x[5m])", ">"
// and 1. Querying the whole expression returns only the samples that fire, so the chart plots the left side and
// draws the right side as the threshold. ok is false when there is no comparison with a number to split.
func Split(expr string) (left, op string, threshold float64, ok bool) {
	e, err := metricsql.Parse(expr)
	if err != nil {
		return "", "", 0, false
	}
	for {
		be, isBin := e.(*metricsql.BinaryOpExpr)
		if !isBin {
			return "", "", 0, false
		}
		switch strings.ToLower(be.Op) {
		case "and", "unless":
			// "x > 1 and on() hour() > 8": the first operand is the measured one.
			e = be.Left
			continue
		}
		if !metricsql.IsBinaryOpCmp(be.Op) || be.Bool {
			return "", "", 0, false
		}
		if n, isNum := be.Right.(*metricsql.NumberExpr); isNum {
			return string(be.Left.AppendString(nil)), be.Op, n.N, true
		}
		if n, isNum := be.Left.(*metricsql.NumberExpr); isNum {
			return string(be.Right.AppendString(nil)), flip(be.Op), n.N, true
		}
		return "", "", 0, false
	}
}

func flip(op string) string {
	return map[string]string{">": "<", "<": ">", ">=": "<=", "<=": ">=", "==": "==", "!=": "!="}[op]
}

// Prometheus reads a range from a Prometheus HTTP API.
type Prometheus struct {
	URL       string
	HTTP      *http.Client
	UserAgent string
}

type rangeAnswer struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// Range runs query_range over [start, end].
func (p *Prometheus) Range(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]Series, error) {
	q := url.Values{"query": {query}, "start": {strconv.FormatInt(start.Unix(), 10)},
		"end": {strconv.FormatInt(end.Unix(), 10)}, "step": {strconv.Itoa(int(step / time.Second))}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.URL, "/")+"/api/v1/query_range?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", p.UserAgent)
	res, err := p.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var a rangeAnswer
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&a); err != nil {
		return nil, fmt.Errorf("prometheus: HTTP %d, unreadable answer", res.StatusCode)
	}
	if a.Status != "success" {
		return nil, errors.New("prometheus: " + a.Error)
	}
	var out []Series
	for _, r := range a.Data.Result {
		s := Series{Name: seriesName(r.Metric)}
		for _, v := range r.Values {
			ts, _ := v[0].(float64)
			str, _ := v[1].(string)
			f, err := strconv.ParseFloat(str, 64)
			if err != nil {
				continue
			}
			s.Points = append(s.Points, Point{T: time.Unix(0, int64(ts*1e9)), V: f})
		}
		if len(s.Points) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

func seriesName(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if k != "__name__" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

// rankSeries puts the series that matter first: those whose labels match a firing alert, then by their peak in
// the direction that fires.
func rankSeries(ss []Series, firing []map[string]string, op string) {
	matches := func(s Series) bool {
		for _, f := range firing {
			ok := true
			for _, part := range strings.Split(s.Name, ",") {
				k, v, _ := strings.Cut(part, "=")
				if fv, has := f[k]; has && fv != v {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	peak := func(s Series) float64 {
		best := s.Points[0].V
		for _, p := range s.Points {
			if strings.HasPrefix(op, "<") {
				if p.V < best {
					best = p.V
				}
			} else if p.V > best {
				best = p.V
			}
		}
		if strings.HasPrefix(op, "<") {
			return -best
		}
		return best
	}
	sort.SliceStable(ss, func(i, j int) bool {
		mi, mj := matches(ss[i]), matches(ss[j])
		if mi != mj {
			return mi
		}
		return peak(ss[i]) > peak(ss[j])
	})
}
