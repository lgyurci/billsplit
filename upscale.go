package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
)

// Vision models tile the image into fixed-size patches (28 px for Qwen-VL),
// so a small photo, like a 338×450 thumbnail from a chat app, gets only a few
// hundred image tokens and the model can't make out the line items. Enlarge
// such images before sending them. Big images are left alone; the browser
// already scales those down before upload.
const minLongSide = 1600

// upscaleSmall returns a bigger JPEG version of img if its long side is under
// minLongSide, or the input unchanged if it's big enough or can't be decoded
// (e.g. WebP, which the standard library can't read).
func upscaleSmall(img []byte) (out []byte, mime string, changed bool) {
	src, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		return img, "", false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	long := max(w, h)
	if long == 0 || long >= minLongSide {
		return img, "", false
	}
	scale := min(float64(minLongSide)/float64(long), 6)
	nw, nh := int(float64(w)*scale+0.5), int(float64(h)*scale+0.5)

	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	bilinear(dst, rgba)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}); err != nil {
		return img, "", false
	}
	return buf.Bytes(), "image/jpeg", true
}

func bilinear(dst, src *image.RGBA) {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := dst.Bounds().Dx(), dst.Bounds().Dy()
	at := func(x, y int) color.RGBA {
		x = min(max(x, 0), sw-1)
		y = min(max(y, 0), sh-1)
		i := y*src.Stride + x*4
		p := src.Pix[i : i+4 : i+4]
		return color.RGBA{p[0], p[1], p[2], p[3]}
	}
	for y := 0; y < dh; y++ {
		fy := (float64(y)+0.5)*float64(sh)/float64(dh) - 0.5
		y0 := int(fy)
		if fy < 0 {
			y0 = -1
		}
		ty := fy - float64(y0)
		for x := 0; x < dw; x++ {
			fx := (float64(x)+0.5)*float64(sw)/float64(dw) - 0.5
			x0 := int(fx)
			if fx < 0 {
				x0 = -1
			}
			tx := fx - float64(x0)
			c00, c10, c01, c11 := at(x0, y0), at(x0+1, y0), at(x0, y0+1), at(x0+1, y0+1)
			mix := func(a, b, c, d uint8) uint8 {
				top := float64(a)*(1-tx) + float64(b)*tx
				bot := float64(c)*(1-tx) + float64(d)*tx
				return uint8(top*(1-ty) + bot*ty + 0.5)
			}
			i := y*dst.Stride + x*4
			dst.Pix[i] = mix(c00.R, c10.R, c01.R, c11.R)
			dst.Pix[i+1] = mix(c00.G, c10.G, c01.G, c11.G)
			dst.Pix[i+2] = mix(c00.B, c10.B, c01.B, c11.B)
			dst.Pix[i+3] = 255
		}
	}
}
