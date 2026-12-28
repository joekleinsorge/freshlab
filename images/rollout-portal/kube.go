package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Kube is a minimal Kubernetes API client. The portal needs a handful of GETs,
// merge patches and creates, so the standard library is enough and keeps the
// image free of third-party code.
type Kube struct {
	base      string
	client    *http.Client
	tokenFile string // empty when talking to `kubectl proxy`
}

// APIError carries the API server's own message, which is what the page
// shows when, for example, Kargo refuses a Promotion.
type APIError struct {
	Code    int
	Message string
}

func (e *APIError) Error() string { return e.Message }

func isNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

// NewInClusterKube uses the pod's ServiceAccount.
func NewInClusterKube() (*Kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a cluster; pass -kube-api to use kubectl proxy")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("cluster CA bundle has no certificates")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &Kube{
		base:      "https://" + net.JoinHostPort(host, port),
		client:    &http.Client{Transport: transport, Timeout: 10 * time.Second},
		tokenFile: serviceAccountDir + "/token",
	}, nil
}

// NewProxyKube talks to an already-authenticated endpoint such as
// `kubectl proxy`, for running the portal on a workstation.
func NewProxyKube(base string) *Kube {
	return &Kube{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 10 * time.Second}}
}

func (k *Kube) do(ctx context.Context, method, path, contentType string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if k.tokenFile != "" {
		// Projected tokens rotate, so read the file on every request.
		token, err := os.ReadFile(k.tokenFile)
		if err != nil {
			return fmt.Errorf("read service account token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &status)
		if status.Message == "" {
			status.Message = fmt.Sprintf("%s %s: %s", method, path, resp.Status)
		}
		return &APIError{Code: resp.StatusCode, Message: status.Message}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (k *Kube) Get(ctx context.Context, path string, out any) error {
	return k.do(ctx, http.MethodGet, path, "", nil, out)
}

// MergePatch applies a JSON merge patch. Status changes go to the /status
// subresource, exactly as `kubectl argo rollouts` sends them.
func (k *Kube) MergePatch(ctx context.Context, path string, patch any) error {
	return k.do(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

func (k *Kube) Create(ctx context.Context, path string, obj any, out any) error {
	return k.do(ctx, http.MethodPost, path, "application/json", obj, out)
}

func (k *Kube) Delete(ctx context.Context, path string) error {
	return k.do(ctx, http.MethodDelete, path, "", nil, nil)
}

func isConflict(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusConflict
}
