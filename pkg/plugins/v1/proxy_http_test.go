package v1

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func allowLoopback(t *testing.T) {
	t.Helper()
	resetAllowTargets(t)
	setAllowTargets(t, []string{"127.0.0.1"})
}

func TestHandleHTTPRequestTimeoutMilliseconds(t *testing.T) {
	allowLoopback(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, "slow-ok")
	}))
	defer server.Close()

	t.Run("100ms times out before 300ms response", func(t *testing.T) {
		_, err := HandleHTTPRequest(context.Background(), HTTPRequest{
			Method: http.MethodGet, URL: server.URL, Timeout: 100,
		})
		if err == nil {
			t.Fatal("expected timeout error, got success (毫秒语义被当成秒?)")
		}
	})

	t.Run("2000ms allows 300ms response", func(t *testing.T) {
		resp, err := HandleHTTPRequest(context.Background(), HTTPRequest{
			Method: http.MethodGet, URL: server.URL, Timeout: 2000,
		})
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if resp.Body != "slow-ok" || resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})
}

func TestHandleHTTPRequestDefaultTimeout(t *testing.T) {
	allowLoopback(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	resp, err := HandleHTTPRequest(context.Background(), HTTPRequest{
		Method: http.MethodGet, URL: server.URL,
	})
	if err != nil || resp.Body != "ok" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestHandleHTTPRequestOversizeResponse(t *testing.T) {
	allowLoopback(t)
	payload := bytes.Repeat([]byte("a"), MaxHTTPResponseBytes+1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer server.Close()

	_, err := HandleHTTPRequest(context.Background(), HTTPRequest{
		Method: http.MethodGet, URL: server.URL, Timeout: 10000,
	})
	if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_RESPONSE_TOO_LARGE") {
		t.Fatalf("want LOCAL_AGENT_RESPONSE_TOO_LARGE, got %v", err)
	}
}

func TestHandleHTTPRequestForbiddenTarget(t *testing.T) {
	allowLoopback(t)
	_, err := HandleHTTPRequest(context.Background(), HTTPRequest{
		Method: http.MethodGet, URL: "http://8.8.8.8/api",
	})
	if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
		t.Fatalf("want LOCAL_AGENT_TARGET_FORBIDDEN, got %v", err)
	}
}

func TestHandleHTTPRequestHeadersAndContentType(t *testing.T) {
	allowLoopback(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.Header.Get("X-Custom"), r.Header.Get("Content-Type"), r.Method)
	}))
	defer server.Close()

	resp, err := HandleHTTPRequest(context.Background(), HTTPRequest{
		Method:      http.MethodPost,
		URL:         server.URL,
		Headers:     map[string]string{"X-Custom": "v1"},
		ContentType: "text/plain",
		Body:        "data",
		Timeout:     2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body != "v1|text/plain|POST" {
		t.Fatalf("unexpected echo: %q", resp.Body)
	}
}
