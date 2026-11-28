package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

const bufferedSSERequest = `{"model":"muse-default","messages":[{"role":"user","content":"synthetic final-only test"}],"stream":true}`

func openTestSSE(t *testing.T, server *httptest.Server, ctx context.Context) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(bufferedSSERequest))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = listenAddress
	request.Header.Set("Authorization", "Bearer "+testKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func nextSSEFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var result strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("SSE frame ended unexpectedly: %v", err)
		}
		result.WriteString(line)
		if line == "\n" {
			return result.String()
		}
	}
}

func TestSSEBufferedBackendStartsImmediatelyAndKeepsAliveBeforeFinal(t *testing.T) {
	g, client := fixture(t, true)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	client.fn = func(ctx context.Context, delta func(string)) (*muse.ChatResult, error) {
		// The SDK owns the buffered commentary/final distinction. Until it
		// returns its final callback, the gateway emits no invented content.
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		delta("Only the final answer")
		return &muse.ChatResult{Text: "Only the final answer"}, nil
	}
	server := httptest.NewServer(g)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 23*time.Second)
	defer cancel()
	started := time.Now()
	response := openTestSSE(t, server, ctx)
	defer response.Body.Close()
	if time.Since(started) > time.Second || response.StatusCode != 200 || !strings.Contains(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal("buffered backend delayed the SSE headers")
	}
	reader := bufio.NewReader(response.Body)
	role := nextSSEFrame(t, reader)
	if !strings.Contains(role, `"role":"assistant"`) || strings.Contains(role, `"content"`) {
		t.Fatal("initial frame was not a content-free role")
	}
	heartbeat := nextSSEFrame(t, reader)
	if heartbeat != ": keepalive\n\n" || time.Since(started) < 14*time.Second {
		t.Fatal("missing flushed 15-second comment while backend remained blocked")
	}
	unblock()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(rest), `"content":"Only the final answer"`) != 1 || !strings.Contains(string(rest), `"finish_reason":"stop"`) || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
		t.Fatal("final answer was duplicated, missing or unterminated")
	}
	if client.calls.Load() != 1 {
		t.Fatal("SSE keepalive repeated the backend request")
	}
}

func TestSSEBufferedFailureUsesErrorFrameAndDoneWithoutSuccess(t *testing.T) {
	g, client := fixture(t, true)
	client.fn = func(context.Context, func(string)) (*muse.ChatResult, error) {
		return nil, &muse.NoRetry{Err: errors.New("synthetic-private-provider-error")}
	}
	server := httptest.NewServer(g)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response := openTestSSE(t, server, ctx)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	value := string(body)
	if response.StatusCode != 200 || !strings.Contains(value, `"role":"assistant"`) || !strings.Contains(value, "upstream_state_unknown") || !strings.HasSuffix(value, "data: [DONE]\n\n") || strings.Contains(value, `"finish_reason":"stop"`) || strings.Contains(value, "synthetic-private-provider-error") {
		t.Fatal("buffered failure was hidden or pretended success")
	}
	if client.calls.Load() != 1 {
		t.Fatal("buffered failure retried backend")
	}
}

func TestSSECancelPropagatesAndHandlerJoinsHeartbeat(t *testing.T) {
	g, client := fixture(t, true)
	backendCanceled, returned := make(chan struct{}), make(chan struct{})
	client.fn = func(ctx context.Context, _ func(string)) (*muse.ChatResult, error) {
		<-ctx.Done()
		close(backendCanceled)
		return nil, ctx.Err()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		g.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	response := openTestSSE(t, server, ctx)
	nextSSEFrame(t, bufio.NewReader(response.Body))
	cancel()
	response.Body.Close()
	for _, signal := range []<-chan struct{}{backendCanceled, returned} {
		select {
		case <-signal:
		case <-time.After(time.Second):
			t.Fatal("cancellation left backend or keepalive handler running")
		}
	}
	g.mu.Lock()
	busy := g.busy
	g.mu.Unlock()
	if busy || client.calls.Load() != 1 {
		t.Fatal("cancelled request retained busy state or was replayed")
	}
}

type serializedStreamWriter struct {
	*httptest.ResponseRecorder
	active, overlap atomic.Int32
	writes          atomic.Int32
	failAt          int32
}

func (w *serializedStreamWriter) enter() {
	if !w.active.CompareAndSwap(0, 1) {
		w.overlap.Store(1)
	}
}
func (w *serializedStreamWriter) Write(body []byte) (int, error) {
	w.enter()
	defer w.active.Store(0)
	if count := w.writes.Add(1); w.failAt != 0 && count >= w.failAt {
		return 0, errors.New("synthetic-write-failure")
	}
	return w.ResponseRecorder.Write(body)
}
func (w *serializedStreamWriter) WriteString(body string) (int, error) {
	return w.Write([]byte(body))
}
func (w *serializedStreamWriter) Flush() {
	w.enter()
	defer w.active.Store(0)
	w.ResponseRecorder.Flush()
}

func TestEventStreamConcurrentFramesAndKeepaliveAreSerialized(t *testing.T) {
	writer := &serializedStreamWriter{ResponseRecorder: httptest.NewRecorder()}
	stream := &eventStream{w: writer, id: "synthetic", created: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream.begin()
	stop := stream.keepalive(ctx, cancel, time.Millisecond)
	var tasks sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			for index := 0; index < 100; index++ {
				stream.chunk(map[string]string{"content": "final"}, nil)
				stream.failure()
			}
		}()
	}
	tasks.Wait()
	stop()
	stop() // join remains safe on the handler's explicit call and defer.
	stream.done()
	before := writer.Body.String()
	time.Sleep(5 * time.Millisecond)
	stream.comment()
	stream.chunk(map[string]string{"content": "late"}, nil)
	if writer.overlap.Load() != 0 || before != writer.Body.String() || !strings.HasSuffix(before, "data: [DONE]\n\n") {
		t.Fatal("concurrent or late response writes escaped serialization")
	}
	for _, frame := range strings.Split(before, "\n\n") {
		if frame == "" || strings.HasPrefix(frame, ":") || frame == "data: [DONE]" {
			continue
		}
		if !strings.HasPrefix(frame, "data: ") || !json.Valid([]byte(strings.TrimPrefix(frame, "data: "))) {
			t.Fatal("heartbeat corrupted a JSON data frame")
		}
	}
}

func TestEventStreamKeepaliveWriteFailureCancelsAndStops(t *testing.T) {
	writer := &serializedStreamWriter{ResponseRecorder: httptest.NewRecorder(), failAt: 2}
	stream := &eventStream{w: writer, id: "synthetic", created: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream.begin()
	stop := stream.keepalive(ctx, cancel, time.Millisecond)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("heartbeat write failure did not cancel backend context")
	}
	stop()
	if stream.failure() == nil || writer.writes.Load() != 2 {
		t.Fatal("failed heartbeat kept writing")
	}
}

func TestSSEValidationAndBusyResponsesStayJSONBeforeStart(t *testing.T) {
	for _, state := range []string{"busy", "account_missing", "unauthorized"} {
		t.Run(state, func(t *testing.T) {
			g, client := fixture(t, state != "account_missing")
			if state == "busy" {
				g.busy = true
			}
			response := request(g, "POST", "/v1/chat/completions", bufferedSSERequest, state != "unauthorized")
			if response.Code == 200 || strings.Contains(response.Header().Get("Content-Type"), "event-stream") || strings.Contains(response.Body.String(), `"role":"assistant"`) || client.calls.Load() != 0 {
				t.Fatal("SSE started before input/account/busy checks passed")
			}
		})
	}
}
