package oxly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// HTTP is the transport of Client and Platform. Use it for endpoints without a method of their own.
type HTTP struct {
	BaseURL string
	// Retries is the number of extra attempts after a 429, 502, 503, 504 or network failure. Only reads are repeated.
	Retries int

	client *http.Client
	token  func() string
}

// Get reads a public endpoint into out.
func (h *HTTP) Get(ctx context.Context, path string, query url.Values, out any) error {
	return h.Do(ctx, http.MethodGet, path, query, nil, false, out)
}

// Do sends a request. auth adds the login token; out may be nil, a *string for plain text, or a JSON target.
func (h *HTTP) Do(ctx context.Context, method, path string, query url.Values, body any, auth bool, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	token := ""
	if auth {
		if token = h.token(); token == "" {
			return Errorf("not_logged_in", "this call needs a login: call Login first or set a token")
		}
	}
	target := strings.TrimRight(h.BaseURL, "/") + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	retries := 0
	if method == http.MethodGet {
		retries = h.Retries
	}
	for attempt := 0; ; attempt++ {
		wait := time.Duration(float64(250*time.Millisecond) * float64(int(1)<<attempt) * (1 + rand.Float64()))
		text, retryAfter, err := h.once(ctx, method, target, payload, token, path)
		if err == nil {
			switch o := out.(type) {
			case nil:
				return nil
			case *string:
				*o = string(text)
				return nil
			}
			if err := json.Unmarshal(text, out); err != nil {
				return &Error{Code: "invalid_response", Message: path + ": unexpected answer", Err: err}
			}
			return nil
		}
		var e *Error
		if !errors.As(err, &e) {
			return err
		}
		again := e.Code == "network_error" || e.Code == "timeout" || e.Status == 429 || (e.Status >= 502 && e.Status <= 504)
		if !again || attempt >= retries || ctx.Err() != nil || retryAfter > time.Minute {
			return err
		}
		if retryAfter > 0 {
			wait = retryAfter
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func (h *HTTP) once(ctx context.Context, method, target string, payload []byte, token, path string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, invalid("bad URL: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := h.client.Do(req)
	var text []byte
	if err == nil {
		defer res.Body.Close()
		text, err = io.ReadAll(io.LimitReader(res.Body, 64<<20))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, 0, &Error{Code: "timeout", Message: h.BaseURL + " did not answer in time", Err: err}
		}
		return nil, 0, &Error{Code: "network_error", Message: "cannot reach " + h.BaseURL, Err: err}
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return text, 0, nil
	}
	var b struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(text, &b) // 429 and proxy errors have no JSON body
	if b.Code == "" {
		b.Code = map[int]string{401: "unauthorized", 403: "forbidden", 404: "not_found", 429: "rate_limited"}[res.StatusCode]
	}
	if b.Code == "" {
		b.Code = fmt.Sprintf("http_%d", res.StatusCode)
	}
	if b.Error == "" {
		b.Error = fmt.Sprintf("HTTP %d", res.StatusCode)
	}
	after, _ := strconv.Atoi(res.Header.Get("Retry-After"))
	return nil, time.Duration(after) * time.Second, &Error{Code: b.Code, Message: path + ": " + b.Error, Status: res.StatusCode}
}
