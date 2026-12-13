package main

import (
	"bytes"
	"image"
	"image/color"
	"strings"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"

	"github.com/anypush/anypush-alertmanager/internal/relay"
)

// The login QR printed to the log decodes to the approval address.
func TestLoginQRDecodes(t *testing.T) {
	var out bytes.Buffer
	a := &app{errw: &out}
	link := "https://anypush.app/h/oauth/connect?code=ABCD-EFGH"
	a.showCode(&relay.DeviceAuth{VerificationURI: "https://anypush.app/h/oauth/connect", VerificationURIComplete: link,
		UserCode: "ABCD-EFGH", ExpiresIn: 300})
	text := out.String()
	if !strings.Contains(text, "enter the code ABCD-EFGH") || !strings.Contains(text, "5 minutes") {
		t.Fatalf("no typed fallback:\n%s", text)
	}
	// Half blocks: each character is two modules, a filled half is light (the terminal's foreground).
	var rows [][]bool // true = light
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, "█") || strings.Trim(line, "█▀▄ ") != "" {
			continue
		}
		var top, bottom []bool
		for _, r := range line {
			top = append(top, r == '█' || r == '▀')
			bottom = append(bottom, r == '█' || r == '▄')
		}
		rows = append(rows, top, bottom)
	}
	if len(rows) < 21 {
		t.Fatalf("no QR in the output:\n%s", text)
	}
	const scale, pad = 6, 8
	w := len(rows[0])
	img := image.NewGray(image.Rect(0, 0, (w+2*pad)*scale, (len(rows)+2*pad)*scale))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	for y, row := range rows {
		for x, light := range row {
			if light {
				continue
			}
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetGray((x+pad)*scale+dx, (y+pad)*scale+dy, color.Gray{})
				}
			}
		}
	}
	bmp, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	res, err := qrcode.NewQRCodeReader().Decode(bmp, nil)
	if err != nil {
		t.Fatalf("decode: %v\n%s", err, text)
	}
	if res.GetText() != link {
		t.Fatalf("decoded %q", res.GetText())
	}
}
