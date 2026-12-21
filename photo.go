package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

const (
	maxPhotoBytes  = 5 << 20
	maxPhotoPixels = 16_000_000
)

type photoInput struct {
	ID     string `json:"id" jsonschema:"UID of an active recipe"`
	URL    string `json:"image_url,omitempty" jsonschema:"Direct public HTTPS image URL, without redirects"`
	Base64 string `json:"image_base64,omitempty" jsonschema:"Raw standard base64, without a data URL prefix"`
}

// IsGlobalUnicast includes some special-use networks. For IPv6 allow only
// global unicast allocations, excluding transition and documentation ranges.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicImageIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || ip.Is6() && ip.As16()[0]>>5 != 1 {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// Check the actual resolved destination immediately before each connect.
// Never send Paprika headers, use environment proxies or follow redirects.
func photoClient() *http.Client {
	dialer := net.Dialer{Timeout: 10 * time.Second, ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
		dst, err := netip.ParseAddrPort(addr)
		if err != nil || !publicImageIP(dst.Addr()) {
			return errors.New("non-public photo address")
		}
		return nil
	}}
	return &http.Client{
		Transport:     &http.Transport{DialContext: dialer.DialContext, DisableCompression: true, DisableKeepAlives: true},
		Timeout:       25 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func downloadPhoto(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil ||
		(req.URL.Port() != "" && req.URL.Port() != "443") {
		return nil, errors.New("image_url must be a public HTTPS URL on port 443 without user information")
	}
	req.Header.Set("Accept", "image/jpeg, image/png")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not download image from public HTTPS host")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("photo download returned HTTP %d; use a direct image URL", resp.StatusCode)
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (media != "image/jpeg" && media != "image/png") {
		return nil, errors.New("image server must return image/jpeg or image/png")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPhotoBytes+1))
	if err != nil || len(data) > maxPhotoBytes || http.DetectContentType(data) != media {
		return nil, errors.New("unreadable, oversized or mislabeled image")
	}
	return data, nil
}

func prepareJPEG(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > maxPhotoBytes {
		return nil, errors.New("image must be nonempty and at most 5 MiB")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, errors.New("expected a JPEG or PNG image")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPhotoPixels/cfg.Height {
		return nil, errors.New("image exceeds 16 megapixels")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid image data")
	}
	// Preserve JPEG bytes (including orientation) and flatten transparent PNGs
	// on white before hashing the exact file that Paprika will receive.
	if format == "jpeg" {
		return data, nil
	}
	dst := image.NewRGBA(img.Bounds())
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, image.Point{}, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 90}); err != nil || buf.Len() > maxPhotoBytes {
		return nil, errors.New("converted JPEG must be at most 5 MiB")
	}
	return buf.Bytes(), nil
}

func (l *library) setRecipePhoto(ctx context.Context, s *snapshot, in photoInput) (record, error) {
	if (in.Base64 == "") == (in.URL == "") {
		return nil, errors.New("provide exactly one of image_url or image_base64")
	}
	if r := s.recipes[in.ID]; r == nil || r["in_trash"] == true || r["deleted"] == true {
		return nil, errors.New("active recipe ID not found")
	}
	var data []byte
	var err error
	if in.URL != "" {
		data, err = downloadPhoto(ctx, photoClient(), in.URL)
		if err != nil {
			return nil, err
		}
	} else {
		encoded := strings.TrimSpace(in.Base64)
		if len(encoded) > base64.StdEncoding.EncodedLen(maxPhotoBytes) {
			return nil, errors.New("base64 image exceeds 5 MiB decoded")
		}
		data, err = base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			return nil, errors.New("invalid image_base64")
		}
	}
	photo, err := prepareJPEG(data)
	if err != nil {
		return nil, err
	}
	return l.write(ctx, recipeEdit{action: setPhoto, id: in.ID, photo: photo})
}
