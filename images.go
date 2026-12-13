package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	previewEdge = 1536     // longest side of a preview, in pixels
	thumbEdge   = 768      // longest side of a thumbnail: what a job's result carries
	maxPixels   = 80 << 20 // refuse to decode anything larger
	maxRefBytes = 25 << 20
)

var mimeByFormat = map[string]string{"png": "image/png", "jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp"}

func describeImage(path string) (w, h int, mime string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, "", err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, "", err
	}
	mime = mimeByFormat[format]
	if mime == "" {
		return 0, 0, "", fmt.Errorf("unsupported image format %q", format)
	}
	return cfg.Width, cfg.Height, mime, nil
}

// makePreview writes a JPEG no larger than previewEdge on its longest side.
// Transparency is flattened onto white; the original file keeps its alpha.
func makePreview(src, dst string) error { return makeJPEG(src, dst, previewEdge, 84) }

// makeThumb writes the small JPEG a job's result carries: several of them
// have to fit in one tool result.
func makeThumb(src, dst string) error { return makeJPEG(src, dst, thumbEdge, 78) }

func makeJPEG(src, dst string, edge, quality int) error {
	w, h, _, err := describeImage(src)
	if err != nil {
		return err
	}
	if w <= 0 || h <= 0 || w*h > maxPixels {
		return errors.New("image is too large to preview")
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	pw, ph := w, h
	if long := max(w, h); long > edge {
		pw, ph = max(1, w*edge/long), max(1, h*edge/long)
	}
	out := image.NewRGBA(image.Rect(0, 0, pw, ph))
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(out, out.Bounds(), img, img.Bounds(), xdraw.Over, nil)
	tmp := dst + ".tmp"
	o, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := jpeg.Encode(o, out, &jpeg.Options{Quality: quality}); err != nil {
		o.Close()
		os.Remove(tmp)
		return err
	}
	if err := o.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

type refFile struct {
	Path  string
	Label string
}

func validSize(size string) bool {
	w, h := dimensions(size)
	return w > 0 && h > 0 && w*h <= maxPixels
}

func dimensions(size string) (w, h int) {
	if sizeRe.MatchString(size) {
		fmt.Sscanf(size, "%dx%d", &w, &h)
	}
	return
}

// Native artifacts can be JPEG. Normalize them to the gallery's PNG outputs,
// center-cropping to the requested aspect before scaling, never stretching.
func savePNG(src, dst, size string) error {
	w, h, mime, err := describeImage(src)
	if err != nil {
		return err
	}
	if w <= 0 || h <= 0 || w*h > maxPixels {
		return errors.New("generated image is too large")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	tw, th := dimensions(size)
	if mime == "image/png" && (size == "" || (tw == w && th == h)) {
		_, err = io.Copy(out, in)
	} else {
		var img image.Image
		img, _, err = image.Decode(in)
		if err == nil {
			if size != "" && (tw != w || th != h) {
				cw, ch := max(1, min(w, h*tw/th)), max(1, min(h, w*th/tw))
				crop := image.Rect(0, 0, cw, ch).Add(image.Pt((w-cw)/2, (h-ch)/2))
				scaled := image.NewRGBA(image.Rect(0, 0, tw, th))
				xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), img, crop, draw.Src, nil)
				img = scaled
			}
			err = png.Encode(out, img)
		}
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ingestRefs resolves each reference to a file Antigravity can open: an image id of
// this server, a data: URI, or an https URL that is fetched into the session.
func (e *Engine) ingestRefs(ctx context.Context, sid string, refs []string) ([]refFile, error) {
	var out []refFile
	for i, ref := range refs {
		ref = strings.TrimSpace(ref)
		switch {
		case imageIDRe.MatchString(ref):
			path, _, err := e.ImagePath(ref, "full")
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(ref, sid+"-") {
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				path, err = e.storeRef(sid, data)
				if err != nil {
					return nil, err
				}
			}
			out = append(out, refFile{path, "image " + ref})
		case strings.HasPrefix(ref, "data:"):
			data, err := decodeDataURI(ref)
			if err != nil {
				return nil, fmt.Errorf("reference %d: %w", i+1, err)
			}
			path, err := e.storeRef(sid, data)
			if err != nil {
				return nil, fmt.Errorf("reference %d: %w", i+1, err)
			}
			out = append(out, refFile{path, "supplied image"})
		case strings.HasPrefix(ref, "https://"):
			data, err := fetchImage(ctx, ref)
			if err != nil {
				return nil, fmt.Errorf("reference %d: %w", i+1, err)
			}
			path, err := e.storeRef(sid, data)
			if err != nil {
				return nil, fmt.Errorf("reference %d: %w", i+1, err)
			}
			out = append(out, refFile{path, "supplied image"})
		default:
			return nil, fmt.Errorf("reference %d must be an image id, an https URL or a data: URI", i+1)
		}
	}
	return out, nil
}

func decodeDataURI(uri string) ([]byte, error) {
	head, body, ok := strings.Cut(strings.TrimPrefix(uri, "data:"), ",")
	if !ok || !strings.HasSuffix(head, ";base64") {
		return nil, errors.New("data: URI must be base64")
	}
	if base64.StdEncoding.DecodedLen(len(body)) > maxRefBytes {
		return nil, errors.New("image is larger than 25 MB")
	}
	return base64.StdEncoding.DecodeString(body)
}

var extByMIME = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// storeRef writes reference bytes into the session's refs folder, named by
// content hash, after checking they really are an image.
func (e *Engine) storeRef(sid string, data []byte) (string, error) {
	ext := extByMIME[http.DetectContentType(data)]
	if ext == "" {
		return "", errors.New("not a PNG, JPEG, GIF or WebP image")
	}
	dir := filepath.Join(e.sessionDir(sid), "refs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	path := filepath.Join(dir, hex.EncodeToString(sum[:6])+ext)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	if _, _, _, err := describeImage(path); err != nil {
		os.Remove(path)
		return "", errors.New("image does not decode")
	}
	return path, nil
}

// refFetchConfined is set when the network itself only lets this process
// reach public hosts (an isb egress list, whose proxy answers every name with
// its own private address). The address check below would refuse everything
// there, and is not what keeps the fetch outside.
var refFetchConfined bool

// refClient fetches reference images. The dialer refuses every address that
// is not on the public internet, checked on the address actually connected
// to, so neither a private hostname nor a redirect can reach inside.
var refClient = &http.Client{
	Timeout: 40 * time.Second,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(network, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip := net.ParseIP(host)
				if refFetchConfined {
					return nil
				}
				if ip == nil || !publicIP(ip) {
					return fmt.Errorf("refusing to fetch from %s", host)
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 4 || req.URL.Scheme != "https" {
			return errors.New("too many redirects, or a redirect off https")
		}
		return nil
	},
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func publicIP(ip net.IP) bool {
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || cgnat.Contains(ip))
}

func fetchImage(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "darkroom")
	resp, err := refClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching the image: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRefBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRefBytes {
		return nil, errors.New("image is larger than 25 MB")
	}
	return data, nil
}

// ImagePath returns the file behind an image id. variant is "preview" (the
// downscaled JPEG, falling back to the original), "thumb" (a smaller one, made
// on first use) or "full".
func (e *Engine) ImagePath(id, variant string) (path, mime string, err error) {
	m := imageIDRe.FindStringSubmatch(id)
	if m == nil {
		return "", "", fmt.Errorf("%q is not an image id", id)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	job := e.job(m[1] + "-" + m[2])
	if job == nil {
		return "", "", fmt.Errorf("no image %q", id)
	}
	for _, img := range job.Images {
		if img.ID != id {
			continue
		}
		dir := e.turnDir(job.SessionID, job.Turn)
		if variant == "thumb" {
			thumb := filepath.Join(dir, strings.TrimSuffix(img.File, filepath.Ext(img.File))+".thumb.jpg")
			if _, err := os.Stat(thumb); err == nil {
				return thumb, "image/jpeg", nil
			}
			if makeThumb(filepath.Join(dir, img.File), thumb) == nil {
				return thumb, "image/jpeg", nil
			}
			variant = "preview"
		}
		if variant == "preview" && img.Preview != "" {
			return filepath.Join(dir, img.Preview), "image/jpeg", nil
		}
		return filepath.Join(dir, img.File), img.MIME, nil
	}
	return "", "", fmt.Errorf("no image %q", id)
}
