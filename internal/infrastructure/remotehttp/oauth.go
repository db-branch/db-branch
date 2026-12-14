package remotehttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// BuildTLSConfig constructs a verified TLS 1.3 client configuration for rawURL
// using an explicit CA PEM file or pinned SHA-256 leaf certificate fingerprint.
func BuildTLSConfig(rawURL, caCertPath, expectedSHA256 string) (*tls.Config, error) {
	u, err := ValidateServerURL(rawURL)
	if err != nil {
		return nil, err
	}
	return buildTLSConfig(u.String(), u.Hostname(), caCertPath, expectedSHA256)
}

func newUnauthHTTPClient(opts Options) (*url.URL, *http.Client, error) {
	u, err := ValidateServerURL(opts.URL)
	if err != nil {
		return nil, nil, err
	}
	tlsCfg, err := buildTLSConfig(u.String(), u.Hostname(), opts.CACert, opts.PinnedSHA256)
	if err != nil {
		return nil, nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	hc := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("HTTP redirects are not allowed")
		},
	}
	return u, hc, nil
}

// DoUnauthenticatedJSON sends a JSON HTTP request without a Bearer token.
func DoUnauthenticatedJSON(ctx context.Context, opts Options, method, path string, in, out any) error {
	u, hc, err := newUnauthHTTPClient(opts)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String()+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return doAndDecodeOAuth(hc, req, out)
}

// PostForm sends an application/x-www-form-urlencoded POST request without a Bearer token.
func PostForm(ctx context.Context, opts Options, path string, form url.Values, out any) error {
	u, hc, err := newUnauthHTTPClient(opts)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return doAndDecodeOAuth(hc, req, out)
}

func doAndDecodeOAuth(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return decodeOAuthOrAPIError(resp.StatusCode, raw)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(ct), "application/json") {
		return fmt.Errorf("unexpected response Content-Type %q (expected application/json)", ct)
	}
	return json.Unmarshal(raw, out)
}

func decodeOAuthOrAPIError(status int, raw []byte) error {
	var both struct {
		Error json.RawMessage `json:"error"`
		Desc  string          `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &both)

	var oauthCode string
	if json.Unmarshal(both.Error, &oauthCode) == nil && oauthCode != "" {
		msg := both.Desc
		if msg == "" {
			msg = oauthCode
		}
		return &APIError{Status: status, Code: oauthCode, Message: msg}
	}
	var nested struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(both.Error, &nested)
	if nested.Code == "" {
		nested.Code = fmt.Sprintf("http_%d", status)
	}
	if nested.Message == "" {
		nested.Message = http.StatusText(status)
	}
	return &APIError{Status: status, Code: nested.Code, Message: nested.Message}
}
