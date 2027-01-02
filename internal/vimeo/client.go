// Copyright 2020 Akiomi Kamakura
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package vimeo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/akiomik/vimeo-dl/config"
)

const (
	maxManifestBytes = 64 << 20
	// DefaultRequestTimeout bounds a single manifest or segment request, including its body.
	DefaultRequestTimeout = 30 * time.Minute
)

// RequestError keeps the original error available to callers without putting
// a signed media URL in the message shown by the CLI.
type RequestError struct {
	Err error
}

func (e *RequestError) Error() string {
	if errors.Is(e.Err, context.Canceled) {
		return "HTTP request canceled"
	}
	if errors.Is(e.Err, context.DeadlineExceeded) {
		return "HTTP request timed out"
	}
	var netErr net.Error
	if errors.As(e.Err, &netErr) && netErr.Timeout() {
		return "HTTP request timed out"
	}
	return "HTTP request failed (URL omitted because it may contain access tokens)"
}

func (e *RequestError) Unwrap() error { return e.Err }

// StatusError is a response with a status code outside the 2xx range.
type StatusError struct {
	StatusCode int
	// RetryAfter is the wait the server asked for, or zero.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// Denied reports whether the server refused the URL, which is how an expired
// signature shows.
func (e *StatusError) Denied() bool {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return true
	}
	return false
}

// temporary reports whether the same request may succeed later.
func (e *StatusError) temporary() bool {
	switch e.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return e.RetryAfter <= maxRetryAfter
	}
	return false
}

type Client struct {
	Client    *http.Client
	UserAgent string

	// wait replaces the delay between attempts in tests.
	wait func(context.Context, time.Duration) error
}

func NewClient() *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The default keeps only 2 idle HTTP/1.1 connections per host, so more
	// jobs than that would reconnect for almost every segment.
	transport.MaxIdleConnsPerHost = transport.MaxIdleConns
	httpClient := &http.Client{Transport: transport, Timeout: DefaultRequestTimeout}
	return &Client{Client: httpClient, UserAgent: "vimeo-dl/" + config.Version}
}

func (c *Client) get(ctx context.Context, resourceURL *url.URL) (*http.Response, error) {
	if resourceURL == nil || (resourceURL.Scheme != "http" && resourceURL.Scheme != "https") || resourceURL.Host == "" {
		return nil, errors.New("input must be an absolute HTTP or HTTPS URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL.String(), nil)
	if err != nil {
		return nil, errors.New("invalid HTTP URL")
	}
	req.Header.Set("User-Agent", c.UserAgent)

	res, err := c.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, &RequestError{Err: err}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		res.Body.Close()
		return nil, &StatusError{
			StatusCode: res.StatusCode,
			RetryAfter: parseRetryAfter(res.Header.Get("Retry-After"), time.Now()),
		}
	}

	return res, nil
}

// GetManifest requests and parses a manifest.
func (c *Client) GetManifest(ctx context.Context, resourceURL *url.URL) (*Manifest, error) {
	res, err := c.get(ctx, resourceURL)
	if err != nil {
		return nil, fmt.Errorf("manifest request failed: %w", err)
	}
	defer res.Body.Close()

	if res.ContentLength > maxManifestBytes {
		return nil, errors.New("manifest exceeds size limit")
	}
	jsonBlob, err := io.ReadAll(io.LimitReader(res.Body, maxManifestBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("reading manifest failed: %w", err)
	}
	if len(jsonBlob) > maxManifestBytes {
		return nil, errors.New("manifest exceeds size limit")
	}
	if isHTML(res.Header.Get("Content-Type")) || looksLikeHTML(jsonBlob) {
		return nil, errors.New("manifest response is HTML, not JSON; check the input URL and access permissions")
	}

	manifest := &Manifest{url: resourceURL}
	if err := json.Unmarshal(jsonBlob, manifest); err != nil {
		return nil, fmt.Errorf("manifest response is not valid JSON: %w", err)
	}
	if manifest.ClipId == "" || len(manifest.Video) == 0 {
		return nil, errors.New("manifest is missing clip_id or video tracks; input must be a Vimeo JSON manifest URL")
	}
	if res.Request != nil && res.Request.URL != nil {
		manifest.url = res.Request.URL
	}

	return manifest, nil
}

func isHTML(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && (mediaType == "text/html" || mediaType == "application/xhtml+xml")
}

func looksLikeHTML(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<!doctype html")) ||
		strings.HasPrefix(strings.ToLower(string(trimmed)), "<html")
}
