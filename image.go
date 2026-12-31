package oar

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif" // decoders for LoadImage
	"image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// The pictures the model gets: at most maxImageBytes as sent (base64
// makes 4/3 of it, under the API's 5 MB) and maxImageSide pixels a side;
// a larger one is scaled down (PNG, JPEG, GIF) to imageSide as JPEG.
const (
	maxImageBytes = 3_700_000
	maxImageSide  = 8000
	imageSide     = 2000
	// maxImageFile and maxImagePixels: larger files and pictures are not
	// read at all (a picture that says it is huge would take gigabytes
	// to decode)
	maxImageFile   = 64 << 20
	maxImagePixels = 50_000_000
)

// imageExt are the files the read tool shows as pictures.
var imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

// IsImage reports whether the read tool shows the file at p as a picture.
func IsImage(p string) bool { return imageExt[strings.ToLower(filepath.Ext(p))] }

// LoadImage reads a picture for the model, scaled down when it is too
// large to send.
func LoadImage(path string) (Image, error) {
	if st, err := os.Stat(path); err != nil {
		return Image{}, err
	} else if st.IsDir() {
		return Image{}, fmt.Errorf("%s is a folder", path)
	} else if st.Size() > maxImageFile {
		return Image{}, fmt.Errorf("%s is too large to show (%d MB)", path, st.Size()>>20)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Image{}, err
	}
	mt := http.DetectContentType(b)
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return Image{}, fmt.Errorf("%s is not a picture the model can see (%s)", path, mt)
	}
	big := len(b) > maxImageBytes
	if mt != "image/webp" { // Go reads no webp: it goes as it is, or not at all
		c, _, err := image.DecodeConfig(bytes.NewReader(b))
		if err != nil {
			return Image{}, fmt.Errorf("%s is not a picture that can be read: %v", path, err)
		}
		if c.Width*c.Height > maxImagePixels {
			return Image{}, fmt.Errorf("%s is too large to show (%d×%d pixels)", path, c.Width, c.Height)
		}
		big = big || c.Width > maxImageSide || c.Height > maxImageSide
	}
	if big {
		small, err := shrink(b)
		if err != nil {
			return Image{}, fmt.Errorf("%s is too large to show (%d MB) and could not be made smaller: %v", path, len(b)>>20, err)
		}
		b, mt = small, "image/jpeg"
	}
	return Image{MediaType: mt, Data: base64.StdEncoding.EncodeToString(b), Path: path}, nil
}

// shrink scales a picture down to imageSide pixels on its longer side (each
// new pixel the average of the ones it covers) and encodes it as JPEG.
func shrink(b []byte) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r := src.Bounds()
	w, h := r.Dx(), r.Dy()
	nw, nh := w, h
	if w >= h && w > imageSide {
		nw, nh = imageSide, max(1, h*imageSide/w)
	} else if h > imageSide {
		nw, nh = max(1, w*imageSide/h), imageSide
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0, y1 := r.Min.Y+y*h/nh, r.Min.Y+max((y+1)*h/nh, y*h/nh+1)
		for x := 0; x < nw; x++ {
			x0, x1 := r.Min.X+x*w/nw, r.Min.X+max((x+1)*w/nw, x*w/nw+1)
			var sr, sg, sb, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					cr, cg, cb, _ := src.At(xx, yy).RGBA()
					sr, sg, sb, n = sr+uint64(cr), sg+uint64(cg), sb+uint64(cb), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(sr/n>>8), uint8(sg/n>>8), uint8(sb/n>>8), 255
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	if out.Len() > maxImageBytes {
		return nil, fmt.Errorf("still %d bytes", out.Len())
	}
	return out.Bytes(), nil
}

// seeImage is the read tool on a picture: its words, and the picture.
func seeImage(g Guard, read func(context.Context, json.RawMessage) (string, error)) func(context.Context, json.RawMessage) (string, []Image, error) {
	return func(ctx context.Context, input json.RawMessage) (string, []Image, error) {
		var in struct{ Path string }
		if err := decode(input, &in); err != nil {
			return "", nil, err
		}
		if !IsImage(in.Path) {
			out, err := read(ctx, input)
			return out, nil, err
		}
		p, err := g.Path(in.Path, false)
		if err != nil {
			return "", nil, err
		}
		im, err := LoadImage(p)
		if err != nil {
			return "", nil, err
		}
		what := im.MediaType
		if c, _, err := image.DecodeConfig(bytes.NewReader(unbase64(im.Data))); err == nil {
			what += fmt.Sprintf(", %d×%d", c.Width, c.Height)
		}
		return fmt.Sprintf("the picture %s (%s) is shown below", in.Path, what), []Image{im}, nil
	}
}

// unbase64 is s decoded (nothing when it is not base64).
func unbase64(s string) []byte {
	b, _ := base64.StdEncoding.DecodeString(s)
	return b
}
