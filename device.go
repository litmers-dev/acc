package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Follow platformagentauth/authmd/auth.md. Only the verification URI and
// public user code belong in the terminal. Never forward provider diagnostics.
var errProvider = errors.New("ACC device authorization unavailable. Check the API origin and provider configuration")
var errNetwork = errors.New("ACC authorization network failure")
var errExpired = errors.New("approval expired. Restart onboarding")

func providerJSON(ctx context.Context, client *http.Client, endpoint string, body []byte, result any) (int, error) {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, errProvider
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, errNetwork
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 400 {
		return 0, errProvider
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, result) != nil {
		return 0, errProvider
	}
	return resp.StatusCode, nil
}

type grant struct {
	DeviceCode   string `json:"device_code"`
	UserCode     string `json:"user_code"`
	Verification string `json:"verification_uri"`
	Expires      int    `json:"expires_in"`
	Interval     int    `json:"interval"`
}

func deviceLogin(api string, diag io.Writer) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var metadata struct {
		Agent struct {
			Start        string `json:"device_authorization_endpoint"`
			Token        string `json:"token_endpoint"`
			Verification string `json:"verification_uri"`
		} `json:"agent_auth"`
	}
	ctx := context.Background()
	status, err := providerJSON(ctx, client, api+"/.well-known/oauth-authorization-server", nil, &metadata)
	m := metadata.Agent
	if err != nil || status != 200 || m.Start != api+"/v1/auth/device/start" || m.Token != api+"/v1/auth/device/token" ||
		!strings.HasPrefix(m.Verification, "https://") || validateOrigin(m.Verification) != nil || strings.ContainsAny(m.Verification, " \\") {
		return "", errProvider
	}
	var g grant
	status, err = providerJSON(ctx, client, m.Start, []byte(`{"scope":"usage.read"}`), &g)
	if err != nil || status != 200 || g.DeviceCode == "" || g.Verification != m.Verification || !regexp.MustCompile("^[A-Z0-9]{6}$").MatchString(g.UserCode) ||
		g.Expires < 1 || g.Expires > 900 || g.Interval < 1 || g.Interval > g.Expires {
		return "", errProvider
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(g.Expires)*time.Second)
	defer cancel()
	if _, err := fmt.Fprintf(diag, "Open %s in your browser. Sign up if offered or sign in, complete verification and approve usage.read for your organization.\nUser code: %s\n", g.Verification, g.UserCode); err != nil {
		return "", errProvider
	}
	return pollGrant(ctx, client, m.Token, g, func(delay time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
			return true
		}
	})
}

func pollGrant(ctx context.Context, client *http.Client, endpoint string, g grant, wait func(time.Duration) bool) (string, error) {
	payload, _ := json.Marshal(map[string]string{"device_code": g.DeviceCode})
	interval := time.Duration(g.Interval) * time.Second
	for wait(interval) {
		var r struct {
			Error   string `json:"error"`
			Access  string `json:"access_token"`
			Type    string `json:"token_type"`
			Scope   string `json:"scope"`
			Expires int    `json:"expires_in"`
		}
		status, err := providerJSON(ctx, client, endpoint, payload, &r)
		if ctx.Err() != nil {
			return "", errExpired
		}
		if err == errNetwork {
			interval *= 2
			continue
		}
		if err != nil {
			return "", err
		}
		if status == 200 {
			if r.Error != "" || !strings.EqualFold(r.Type, "Bearer") || r.Expires <= 0 || r.Scope != "usage.read" || !regexp.MustCompile("^[A-Za-z0-9._~-]+$").MatchString(r.Access) {
				return "", errProvider
			}
			return r.Access, nil
		}
		switch r.Error {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return "", errors.New("approval denied. No changes saved")
		case "expired_token":
			return "", errExpired
		default:
			return "", errProvider
		}
	}
	return "", errExpired
}
