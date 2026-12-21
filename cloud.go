package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

const apiBase = "https://www.paprikaapp.com/api/v3/"

// Preserve fields we don't edit, including structured nutrition and future fields.
type record map[string]any

func (r record) str(k string) string {
	s, _ := r[k].(string)
	return s
}

type cloud struct {
	http                              *http.Client
	base                              string
	pace                              *rate.Limiter
	mu                                sync.Mutex
	email, password, token, installID string
}

func newCloud(token, email, password string) *cloud {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 8
	// A slow sync POST must have time to return: unlike GETs, writes are
	// never automatically replayed when the response is lost.
	transport.ResponseHeaderTimeout = 20 * time.Second
	transport.DisableCompression = true
	return &cloud{
		base: apiBase, token: token, email: email, password: password,
		pace:      rate.NewLimiter(5, 1),
		installID: strings.ToUpper(uuid.NewString()),
		http: &http.Client{
			Transport:     transport,
			Timeout:       45 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Never include a request URL (possibly signed), payload or header in errors.
func (c *cloud) request(ctx context.Context, method, address, token, contentType string, body []byte, limit int64) ([]byte, int, error) {
	for attempt := 0; ; attempt++ {
		// Avoid bursts of hundreds of requests during the first sync.
		if token != "" {
			if err := c.pace.Wait(ctx); err != nil {
				return nil, 0, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
		if err != nil {
			return nil, 0, errors.New("invalid request URL")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := c.http.Do(req)
		var status int
		if err == nil {
			status = resp.StatusCode
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			resp.Body.Close()
			if int64(len(data)) > limit {
				return nil, status, errors.New("response exceeds size limit")
			}
			if readErr == nil && status >= 200 && status < 300 {
				return data, status, nil
			}
			if readErr != nil {
				err = errors.New("incomplete response")
			} else {
				err = fmt.Errorf("HTTP %d", status)
				if status < 500 && status != 429 {
					return nil, status, err
				}
			}
		} else if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("network request timed out")
		} else {
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err
			}
			err = fmt.Errorf("network request failed (%T)", err)
		}
		// A lost POST response doesn't mean the write failed. Never replay it blindly.
		if method != http.MethodGet || attempt >= 5 {
			return nil, status, err
		}
		select {
		case <-ctx.Done():
			return nil, status, ctx.Err()
		case <-time.After(400 * time.Millisecond << attempt):
		}
	}
}

func unpack(data []byte, dst any) error {
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if len(data) == 0 && dst == nil {
		return nil
	}
	if json.Unmarshal(data, &envelope) != nil {
		return errors.New("invalid Paprika response")
	}
	switch string(envelope.Error) {
	case "", "null", "false", `""`:
	default:
		return errors.New("Paprika reported an application error")
	}
	if len(envelope.Result) == 0 || string(envelope.Result) == "false" {
		return errors.New("missing or unsuccessful Paprika result")
	}
	if dst == nil {
		return nil
	}
	if string(envelope.Result) == "null" {
		return errors.New("empty Paprika result")
	}
	dec := json.NewDecoder(bytes.NewReader(envelope.Result))
	dec.UseNumber()
	if dec.Decode(dst) != nil {
		return errors.New("unexpected Paprika result format")
	}
	return nil
}

func (c *cloud) credentials(ctx context.Context, rejected string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.token != rejected {
		return c.token, nil
	}
	if c.email == "" || c.password == "" {
		return "", errors.New("Paprika token rejected; replace PAPRIKA_TOKEN")
	}
	form := url.Values{"email": {c.email}, "password": {c.password}, "install_uid": {c.installID}}
	data, _, err := c.request(ctx, "POST", c.base+"account/login/", "", "application/x-www-form-urlencoded", []byte(form.Encode()), 1<<20)
	if err != nil {
		return "", fmt.Errorf("Paprika login: %w", err)
	}
	var result record
	if unpack(data, &result) != nil || result.str("token") == "" {
		return "", errors.New("Paprika login failed; check credentials")
	}
	c.token = result.str("token")
	return c.token, nil
}

func (c *cloud) api(ctx context.Context, method, path, contentType string, body []byte, dst any) error {
	var rejected string
	for {
		token, err := c.credentials(ctx, rejected)
		if err != nil {
			return err
		}
		data, status, err := c.request(ctx, method, c.base+"sync/"+path+"/", token, contentType, body, 32<<20)
		if status == 401 && rejected == "" {
			rejected = token
			continue
		}
		if err == nil {
			err = unpack(data, dst)
		}
		if err != nil {
			return fmt.Errorf("Paprika %s %s: %w", method, strings.Split(path, "/")[0], err)
		}
		return nil
	}
}

func (c *cloud) get(ctx context.Context, path string, dst any) error {
	return c.api(ctx, "GET", path, "", nil, dst)
}

func validID(id string) bool {
	return len(id) > 0 && len(id) <= 256 && id != "." && id != ".." && url.PathEscape(id) == id && !strings.ContainsAny(id, ":;@")
}

func (c *cloud) recipe(ctx context.Context, id string) (record, error) {
	if !validID(id) {
		return nil, errors.New("invalid recipe ID")
	}
	var r record
	if err := c.get(ctx, "recipe/"+id, &r); err != nil {
		return nil, err
	}
	if r.str("uid") != id || r.str("hash") == "" {
		return nil, errors.New("invalid recipe identity or hash")
	}
	return r, nil
}

// Paprika uses one gzipped JSON object for a recipe, but a JSON array for
// categories and planner collections. Only a recipe's main image uses the
// second, raw JPEG part.
func (c *cloud) upload(ctx context.Context, path string, data any, filename string, photo []byte) error {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, err := form.CreateFormFile("data", "file")
	if err != nil {
		return err
	}
	z := gzip.NewWriter(part)
	if err = json.NewEncoder(z).Encode(data); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	if photo != nil {
		// filename is generated locally, never copied from a supplied URL.
		imagePart, err := form.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name="photo_upload"; filename="%s"`, filename)},
			"Content-Type":        {"image/jpeg"},
		})
		if err != nil {
			return err
		}
		if _, err = imagePart.Write(photo); err != nil {
			return err
		}
	}
	if err = form.Close(); err != nil {
		return err
	}
	return c.api(ctx, "POST", path, form.FormDataContentType(), buf.Bytes(), nil)
}

func (c *cloud) notify(ctx context.Context) error {
	return c.api(ctx, "POST", "notify", "", nil, nil)
}

func (c *cloud) image(ctx context.Context, signed string) ([]byte, error) {
	u, err := url.Parse(signed)
	if err != nil || u.User != nil || u.Host != "s3.amazonaws.com" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("unexpected Paprika photo URL")
	}
	u.Scheme = "https"
	data, _, err := c.request(ctx, "GET", u.String(), "", "", nil, 64<<20)
	if err != nil {
		return nil, fmt.Errorf("download photo: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("empty cloud photo; seed the cache from a synced device and retry")
	}
	if !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return nil, errors.New("photo is not an image")
	}
	return data, nil
}
