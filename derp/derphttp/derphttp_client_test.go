// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package derphttp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"tailscale.com/net/netmon"
	"tailscale.com/types/key"
)

func TestConnectNon101ResponseBodyBounded(t *testing.T) {
	const (
		serverResponseBodySize = 1 << 20

		// The error wraps the %q-quoted body in a fixed prefix: caller, target URL,
		// and HTTP status. That's 102 bytes for an IPv4 loopback URL with a 5-digit
		// ephemeral port; an [::1] fallback or a shorter port only shrink it, so 102
		// is an upper bound.
		maxErrPrefixLen = 102
		maxWantLen      = maxErrBodyBytes + maxErrPrefixLen
	)

	// The loft fork dials DERP over WebSockets whenever dialWebsocketFunc is
	// set, which bypasses the HTTP upgrade path this test covers. Turn it off
	// for this test so the bounded read is exercised.
	if dialWebsocketFunc != nil {
		orig := dialWebsocketFunc
		dialWebsocketFunc = nil
		t.Cleanup(func() { dialWebsocketFunc = orig })
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		// Write far more than the client's cap, to test that it bounds the read.
		w.Write(bytes.Repeat([]byte("A"), serverResponseBodySize))
	}))
	defer srv.Close()

	c, err := NewClient(key.NewNode(), srv.URL+"/derp", t.Logf, netmon.NewStatic())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	err = c.Connect(context.Background())
	if err == nil {
		t.Fatal("Connect succeeded against a server that never sent 101; want error")
	}
	msg := err.Error()

	msgLen := len(msg)
	if msgLen > maxWantLen {
		t.Errorf("error string is %d bytes (server sent a %d byte body); want <= %d. "+
			"Is the io.LimitReader around the response body still there?",
			msgLen, serverResponseBodySize, maxWantLen)
	}
	// The server sends far more than the cap, so a short message means the read was truncated too aggressively.
	if msgLen < maxErrBodyBytes {
		t.Errorf("error string is too short: %d bytes; want >= %d", msgLen, maxErrBodyBytes)
	}
	if !strings.Contains(msg, "400 Bad Request") {
		t.Errorf("error %q does not include the HTTP status", msg)
	}
}

// TestConnectNon101ResponseBodyBoundedWebsocket covers the WebSocket dial
// path, which the loft fork uses by default. Its error does not carry the
// response body, so instead of the error length this test counts how much of
// a large non-101 body the server manages to write before the client hangs up.
func TestConnectNon101ResponseBodyBoundedWebsocket(t *testing.T) {
	if dialWebsocketFunc == nil {
		t.Skip("WebSocket dialing is not compiled in")
	}

	const (
		chunkSize = 64 << 10
		maxServed = 256 << 20
		// A bounded client reads about 1 KiB and closes the connection. Socket
		// buffers can still take a few MiB of writes after that, so allow slack.
		// An unbounded client keeps reading and lets the server write far more.
		maxWantWritten = 32 << 20
	)

	written := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		chunk := bytes.Repeat([]byte("A"), chunkSize)
		n := 0
		for n < maxServed {
			m, err := w.Write(chunk)
			n += m
			if err != nil {
				break
			}
		}
		written <- n
	}))
	defer srv.Close()

	c, err := NewClient(key.NewNode(), srv.URL+"/derp", t.Logf, netmon.NewStatic())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.Connect(context.Background()); err == nil {
		t.Fatal("Connect succeeded against a server that never sent 101; want error")
	}

	select {
	case n := <-written:
		t.Logf("server wrote %d bytes of the non-101 body", n)
		if n > maxWantWritten {
			t.Errorf("server wrote %d bytes of the non-101 body before the client hung up; want <= %d. "+
				"Does the WebSocket dial still bound how much of the response body it reads?", n, maxWantWritten)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("server still writing the non-101 body 30s after Connect returned; the client did not close the connection")
	}
}

// TestConnectNon101ResponseBodyNotBuffered checks the property the fix is
// for: on the HTTP upgrade path the client must not hold a large non-101 body
// in memory. Closing the body still reads and discards the rest, so counting
// bytes on the wire does not help here; count the bytes allocated instead.
func TestConnectNon101ResponseBodyNotBuffered(t *testing.T) {
	const (
		serverResponseBodySize = 16 << 20
		chunkSize              = 64 << 10
		// Keeping 1 KiB and discarding the rest allocates little. Buffering the
		// body would allocate at least serverResponseBodySize.
		maxWantAllocated = 4 << 20
	)

	if dialWebsocketFunc != nil {
		orig := dialWebsocketFunc
		dialWebsocketFunc = nil
		t.Cleanup(func() { dialWebsocketFunc = orig })
	}

	// Allocate the server's chunk up front, so the measurement below counts
	// the client's allocations and not the test server's.
	chunk := bytes.Repeat([]byte("A"), chunkSize)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		for n := 0; n < serverResponseBodySize; n += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	c, err := NewClient(key.NewNode(), srv.URL+"/derp", t.Logf, netmon.NewStatic())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = c.Connect(context.Background())
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("Connect succeeded against a server that never sent 101; want error")
	}

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("Connect allocated %d bytes for a %d byte non-101 body", allocated, serverResponseBodySize)
	if allocated > maxWantAllocated {
		t.Errorf("Connect allocated %d bytes for a %d byte non-101 body; want <= %d. "+
			"Is the response body read into memory again?", allocated, serverResponseBodySize, maxWantAllocated)
	}
}
