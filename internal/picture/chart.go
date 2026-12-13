// Package picture makes the image an alert carries: Grafana's own panel, or a one-hour chart of the Prometheus
// rule's expression with its threshold.
package picture

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// Chart is what one picture shows.
type Chart struct {
	Title     string
	Series    []Series      // at most MaxSeries are drawn
	Threshold *float64      // the rule's right-hand side, drawn as a dashed line
	Op        string        // the comparison, for the threshold label: ">"
	Start     time.Time     // left edge
	End       time.Time     // right edge, "now"
	Firing    time.Time     // when the alert began firing; zero for none
	Note      string        // a line under the title, such as "3 series" or "raw query"
	Window    time.Duration // End-Start, for the axis labels
}

// Series is one line.
type Series struct {
	Name   string
	Points []Point
}

// Point is a sample.
type Point struct {
	T time.Time
	V float64
}

// MaxSeries is how many lines a chart draws.
const MaxSeries = 5

// Sizes: 2:1 fits Android's expanded notification picture; text is large enough to read at that size.
const (
	width, height          = 1000, 500
	padL, padR, padT, padB = 110, 40, 92, 56
)

// The light chart surface and inks.
var (
	surface   = color.RGBA{0xff, 0xff, 0xff, 0xff}
	inkStrong = color.RGBA{0x19, 0x19, 0x19, 0xff}
	inkSoft   = color.RGBA{0x66, 0x66, 0x66, 0xff}
	grid      = color.RGBA{0xe7, 0xe7, 0xe7, 0xff}
	line      = color.RGBA{0x25, 0x7d, 0xe0, 0xff}
	behind    = color.RGBA{0xb4, 0xb4, 0xb4, 0xff} // the other series, behind the first
	critical  = color.RGBA{0xdc, 0x3c, 0x3d, 0xff}
	firingBg  = color.RGBA{0xfb, 0xe8, 0xe8, 0xff}
)

var regular = func() *opentype.Font {
	f, err := opentype.Parse(goregular.TTF)
	if err != nil {
		panic(err)
	}
	return f
}()

func face(size float64) font.Face {
	f, _ := opentype.NewFace(regular, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	return f
}

// Render draws the chart as a PNG.
func Render(c Chart) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{surface}, image.Point{}, draw.Src)
	if c.Window == 0 {
		c.Window = c.End.Sub(c.Start)
	}
	series := c.Series
	if len(series) > MaxSeries {
		series = series[:MaxSeries]
	}

	lo, hi := math.Inf(1), math.Inf(-1)
	for _, s := range series {
		for _, p := range s.Points {
			if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
				continue
			}
			lo, hi = math.Min(lo, p.V), math.Max(hi, p.V)
		}
	}
	if c.Threshold != nil {
		lo, hi = math.Min(lo, *c.Threshold), math.Max(hi, *c.Threshold)
	}
	if math.IsInf(lo, 1) {
		return nil, fmt.Errorf("no samples to draw")
	}
	ticks, lo, hi := niceTicks(lo, hi, 4)

	x0, x1 := float64(padL), float64(width-padR)
	y0, y1 := float64(height-padB), float64(padT)
	xOf := func(t time.Time) float64 {
		return x0 + (x1-x0)*float64(t.Sub(c.Start))/float64(c.End.Sub(c.Start))
	}
	yOf := func(v float64) float64 { return y0 + (y1-y0)*(v-lo)/(hi-lo) }

	// The firing span, behind everything.
	if !c.Firing.IsZero() && c.Firing.Before(c.End) {
		fx := math.Max(x0, xOf(c.Firing))
		fill(img, rect(fx, y1, x1, y0), firingBg)
	}
	// Grid and y labels.
	small := face(20)
	for _, v := range ticks {
		y := yOf(v)
		fill(img, rect(x0, y-0.5, x1, y+0.5), grid)
		label := formatValue(v)
		text(img, small, label, int(x0)-12-measure(small, label), int(y)+7, inkSoft)
	}
	// x labels as durations: the phone's clock zone is not known here.
	for i := 0; i <= 4; i++ {
		t := c.Start.Add(time.Duration(i) * c.Window / 4)
		label := "now"
		if i < 4 {
			label = "-" + shortDuration(c.End.Sub(t))
		}
		x := int(xOf(t)) - measure(small, label)/2
		if i == 4 {
			x = int(x1) - measure(small, label)
		}
		text(img, small, label, x, int(y0)+32, inkSoft)
	}
	// Threshold.
	if c.Threshold != nil {
		y := yOf(*c.Threshold)
		for x := x0; x < x1; x += 16 {
			fill(img, rect(x, y-1, math.Min(x+9, x1), y+1), critical)
		}
		label := strings.TrimSpace(c.Op + " " + formatValue(*c.Threshold))
		lw := measure(small, label)
		ly := int(y) - 8
		if ly < padT+18 {
			ly = int(y) + 26
		}
		fill(img, rect(x1-float64(lw)-10, float64(ly)-20, x1, float64(ly)+6), surface)
		text(img, small, label, int(x1)-lw-4, ly, critical)
	}
	// Lines, gaps where samples are missing. Series come ranked (the firing one first): it is drawn last, in
	// blue and named at its end; the others are gray context behind it.
	var lastPt [2]float64
	for i := len(series) - 1; i >= 0; i-- {
		s := series[i]
		col, w := behind, 2.0
		if i == 0 {
			col, w = line, 2.5
		}
		var path [][2]float64
		flush := func() {
			if len(path) > 0 && i == 0 {
				lastPt = path[len(path)-1]
			}
			strokePath(img, path, w, col)
			path = path[:0]
		}
		var prev time.Time
		for _, p := range s.Points {
			if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
				flush()
				continue
			}
			if !prev.IsZero() && p.T.Sub(prev) > c.Window/20 {
				flush()
			}
			path = append(path, [2]float64{xOf(p.T), yOf(p.V)})
			prev = p.T
		}
		flush()
	}
	if len(series) > 1 && series[0].Name != "" && lastPt != [2]float64{} {
		// Name the blue line where it ends, inside the plot, kept clear of the edges.
		name := clipTo(small, series[0].Name, 360)
		nw := measure(small, name)
		lx := min(int(lastPt[0])-nw-8, int(x1)-nw-4)
		ly := int(lastPt[1]) - 12
		if ly < padT+20 {
			ly = int(lastPt[1]) + 28
		}
		text(img, small, name, lx, ly, inkStrong)
	}
	// Title and note.
	big := face(30)
	title := clipTo(big, c.Title, width-padL-padR+70)
	text(img, big, title, 40, 44, inkStrong)
	if c.Note != "" {
		text(img, small, clipTo(small, c.Note, width-80), 40, 74, inkSoft)
	}

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func rect(xa, ya, xb, yb float64) image.Rectangle {
	if ya > yb {
		ya, yb = yb, ya
	}
	return image.Rect(int(math.Round(xa)), int(math.Round(ya)), int(math.Round(xb)), int(math.Round(yb)))
}

func fill(img *image.RGBA, r image.Rectangle, c color.Color) {
	draw.Draw(img, r, &image.Uniform{c}, image.Point{}, draw.Src)
}

func text(img *image.RGBA, f font.Face, s string, x, y int, c color.Color) {
	d := &font.Drawer{Dst: img, Src: &image.Uniform{c}, Face: f, Dot: fixed.P(x, y)}
	d.DrawString(s)
}

func measure(f font.Face, s string) int { return font.MeasureString(f, s).Round() }

func clipTo(f font.Face, s string, px int) string {
	if measure(f, s) <= px {
		return s
	}
	r := []rune(s)
	for len(r) > 1 && measure(f, string(r)+"…") > px {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// strokePath draws an antialiased polyline of the given width with round joins.
func strokePath(img *image.RGBA, pts [][2]float64, w float64, c color.Color) {
	if len(pts) == 0 {
		return
	}
	b := img.Bounds()
	z := vector.NewRasterizer(b.Dx(), b.Dy())
	half := w / 2
	disc := func(x, y float64) {
		const n = 12
		for i := 0; i <= n; i++ {
			// Clockwise, like the segment quads below: opposite windings would cancel where they overlap.
			a := -2 * math.Pi * float64(i) / n
			px, py := float32(x+half*math.Cos(a)), float32(y+half*math.Sin(a))
			if i == 0 {
				z.MoveTo(px, py)
			} else {
				z.LineTo(px, py)
			}
		}
		z.ClosePath()
	}
	for i, p := range pts {
		disc(p[0], p[1])
		if i == 0 {
			continue
		}
		q := pts[i-1]
		dx, dy := p[0]-q[0], p[1]-q[1]
		l := math.Hypot(dx, dy)
		if l == 0 {
			continue
		}
		nx, ny := -dy/l*half, dx/l*half
		z.MoveTo(float32(q[0]+nx), float32(q[1]+ny))
		z.LineTo(float32(p[0]+nx), float32(p[1]+ny))
		z.LineTo(float32(p[0]-nx), float32(p[1]-ny))
		z.LineTo(float32(q[0]-nx), float32(q[1]-ny))
		z.ClosePath()
	}
	z.Draw(img, b, &image.Uniform{c}, image.Point{})
}

// niceTicks picks about n round tick values covering lo..hi and returns the widened range.
func niceTicks(lo, hi float64, n int) ([]float64, float64, float64) {
	if hi == lo {
		d := math.Max(math.Abs(lo)*0.1, 1)
		lo, hi = lo-d, hi+d
	}
	raw := (hi - lo) / float64(n)
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	step := mag
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if m*mag >= raw {
			step = m * mag
			break
		}
	}
	start := math.Floor(lo/step) * step
	end := math.Ceil(hi/step) * step
	var out []float64
	for v := start; v <= end+step/2; v += step {
		out = append(out, math.Round(v/step)*step)
	}
	return out, start, end
}

// formatValue writes a number briefly: 2.4, 1500, 1.5k, 0.002.
func formatValue(v float64) string {
	a := math.Abs(v)
	switch {
	case v == 0:
		return "0"
	case a >= 1e9:
		return strconv.FormatFloat(v/1e9, 'g', 3, 64) + "G"
	case a >= 1e6:
		return strconv.FormatFloat(v/1e6, 'g', 3, 64) + "M"
	case a >= 1e4:
		return strconv.FormatFloat(v/1e3, 'g', 3, 64) + "k"
	}
	return strconv.FormatFloat(v, 'g', 3, 64)
}

func shortDuration(d time.Duration) string {
	if d >= time.Hour && d%time.Hour == 0 {
		return fmt.Sprintf("%d h", d/time.Hour)
	}
	return fmt.Sprintf("%d min", int(d.Round(time.Minute)/time.Minute))
}
