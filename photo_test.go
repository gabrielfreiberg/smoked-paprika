package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestPhotoValidation(t *testing.T) {
	oversized := fixturePNG(t)
	// Retain a valid PNG header while declaring too many pixels.
	binary.BigEndian.PutUint32(oversized[16:20], 5000)
	binary.BigEndian.PutUint32(oversized[20:24], 5000)
	binary.BigEndian.PutUint32(oversized[29:33], crc32.ChecksumIEEE(oversized[12:29]))
	for _, bad := range [][]byte{nil, []byte("not a photo"), fixturePNG(t)[:40], oversized, make([]byte, maxPhotoBytes+1)} {
		if _, err := prepareJPEG(bad); err == nil {
			t.Fatal("accepted invalid image")
		}
	}
	f := &editFixture{recipe: record{"uid": "r", "hash": "old", "in_trash": false}}
	l := f.library(t)
	for _, in := range []photoInput{{ID: "r"}, {ID: "r", Base64: "!"}, {ID: "r", Base64: "AA==", URL: "https://example.com/"}} {
		if _, err := l.setRecipePhoto(t.Context(), l.current.Load(), in); err == nil {
			t.Fatal("accepted invalid photo inputs")
		}
	}
	if len(f.calls) != 0 {
		t.Fatal("invalid photo triggered cloud access")
	}
}

func TestPhotoDownloadBoundaries(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1", "fd00::1", "::ffff:192.168.1.3", "64:ff9b::7f00:1"} {
		if publicImageIP(netip.MustParseAddr(ip)) {
			t.Errorf("accepted non-public address %s", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicImageIP(netip.MustParseAddr(ip)) {
			t.Errorf("rejected public address %s", ip)
		}
	}
	c := photoClient()
	for _, address := range []string{"http://example.org", "https://user:pw@example.org", "https://example.org:4430", "https://127.0.0.1"} {
		if _, err := downloadPhoto(t.Context(), c, address+"?signature=private"); err == nil || strings.Contains(err.Error(), "private") {
			t.Error("unsafe download or leaked signed URL")
		}
	}
	img := fixturePNG(t)
	media := "image/png"
	status := 200
	requests := 0
	c.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Header.Get("Authorization") != "" {
			t.Error("credentials sent with photo request")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}, "Location": {"https://other.example"}}, Body: io.NopCloser(bytes.NewReader(img))}, nil
	})
	const address = "https://example.org/image?signature=private"
	if data, err := downloadPhoto(t.Context(), c, address); err != nil || !bytes.Equal(data, img) {
		t.Fatal("valid photo download failed")
	}
	media = "image/jpeg"
	if _, err := downloadPhoto(t.Context(), c, address); err == nil {
		t.Error("accepted mismatched MIME type")
	}
	status = 302
	if _, err := downloadPhoto(t.Context(), c, address); err == nil || requests != 3 {
		t.Error("followed a redirect")
	}
}
