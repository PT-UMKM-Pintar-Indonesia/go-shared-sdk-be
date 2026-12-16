package sdk_helper

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk_cons "github.com/PT-UMKM-Pintar-Indonesia/shared-sdk/constants"
	sdk_dto "github.com/PT-UMKM-Pintar-Indonesia/shared-sdk/dtos"
)

type failingTransport struct {
	err   error
	calls int32
}

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	atomic.AddInt32(&f.calls, 1)

	return nil, f.err
}

func (f *failingTransport) Calls() int {
	return int(atomic.LoadInt32(&f.calls))
}

func TestNewHttpClient_UnknownTransportErrorIsAnUpstreamFailure(t *testing.T) {
	transport := &failingTransport{err: errors.New("http2: server sent GOAWAY and closed the connection")}

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:       "https://vendor.example/v1/charges",
		Method:    http.MethodPost,
		Body:      `{"amount":1000}`,
		Headers:   map[string]string{"Content-Type": "application/json"},
		Transport: transport,
		Configs:   fastRetryConfigs(),
	})

	if res.StatCode != http.StatusBadGateway {
		t.Fatalf("StatCode = %d, want 502: a transport failure is not a provider 400", res.StatCode)
	}

	if fmt.Sprint(res.ErrCode) != sdk_cons.SNAP_SERVICE_UNAVAILABLE {
		t.Fatalf("ErrCode = %v, want %s", res.ErrCode, sdk_cons.SNAP_SERVICE_UNAVAILABLE)
	}

	if res.Data != nil {
		t.Fatalf("Data = %T, want nil: no provider response exists", res.Data)
	}

	if !strings.Contains(fmt.Sprint(res.ErrMsg), "upstream") {
		t.Fatalf("ErrMsg = %v, want it to name the upstream failure", res.ErrMsg)
	}

	if got := transport.Calls(); got != 1 {
		t.Fatalf("attempts = %d, want 1: a POST without a replay header must not be repeated", got)
	}
}

func TestNewHttpClient_TLSFailureIsAnUpstreamFailure(t *testing.T) {
	transport := &failingTransport{err: x509.UnknownAuthorityError{}}

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:       "https://vendor.example/v1/charges",
		Method:    http.MethodPost,
		Body:      `{"amount":1000}`,
		Headers:   map[string]string{"Content-Type": "application/json"},
		Transport: transport,
		Configs:   fastRetryConfigs(),
	})

	if res.StatCode != http.StatusBadGateway {
		t.Fatalf("StatCode = %d, want 502 for an untrusted certificate", res.StatCode)
	}

	if fmt.Sprint(res.ErrCode) != sdk_cons.SNAP_SERVICE_UNAVAILABLE {
		t.Fatalf("ErrCode = %v, want %s", res.ErrCode, sdk_cons.SNAP_SERVICE_UNAVAILABLE)
	}
}

func TestNewHttpClient_VendorClientErrorKeepsItsStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"responseCode":"4220000"}`)
	}))
	defer server.Close()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:     server.URL,
		Method:  http.MethodPost,
		Body:    `{"amount":1000}`,
		Headers: map[string]string{"Content-Type": "application/json"},
		Configs: fastRetryConfigs(),
	})

	if res.StatCode != http.StatusUnprocessableEntity {
		t.Fatalf("StatCode = %d, want the provider 422", res.StatCode)
	}

	if res.ErrCode != nil {
		t.Fatalf("ErrCode = %v, want nil: the provider answered", res.ErrCode)
	}

	if readData(t, res.Data) != `{"responseCode":"4220000"}` {
		t.Fatal("the provider body must be preserved")
	}
}

func TestNewHttpClient_SNAPExternalIDIsTreatedAsIdempotent(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"responseCode":"5030000"}`)

			return
		}

		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"responseCode":"2004700"}`)
	}))
	defer server.Close()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:    server.URL,
		Method: http.MethodPost,
		Body:   `{"amount":1000}`,
		Headers: map[string]string{
			"Content-Type":  "application/json",
			"X-EXTERNAL-ID": "123456789012",
		},
		Configs: fastRetryConfigs(),
	})

	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("attempts = %d, want 2: X-EXTERNAL-ID makes the POST replay safe", got)
	}

	if res.StatCode != http.StatusOK {
		t.Fatalf("StatCode = %d, want the retried 200", res.StatCode)
	}
}

func TestNewHttpClient_ThrottlingIsRetriedForReplayablePost(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"responseCode":"4290000"}`)

			return
		}

		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"responseCode":"2004700"}`)
	}))
	defer server.Close()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:    server.URL,
		Method: http.MethodPost,
		Body:   `{"amount":1000}`,
		Headers: map[string]string{
			"Content-Type":  "application/json",
			"X-EXTERNAL-ID": "123456789012",
		},
		Configs: fastRetryConfigs(),
	})

	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("attempts = %d, want 2: 429 used to be returned to the caller", got)
	}

	if res.StatCode != http.StatusOK {
		t.Fatalf("StatCode = %d, want 200", res.StatCode)
	}
}

func TestNewHttpClient_PartnerReferenceHeaderIsReplaySafe(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:    server.URL,
		Method: http.MethodPost,
		Body:   `{"amount":1000}`,
		Headers: map[string]string{
			"Content-Type":           "application/json",
			"X-Partner-Reference-No": "PARTNER-REF-1",
		},
		Configs: fastRetryConfigs(),
	})

	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestNewHttpClient_UnsafePostIsNotRetriedOnThrottling(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:     server.URL,
		Method:  http.MethodPost,
		Body:    `{"amount":1000}`,
		Headers: map[string]string{"Content-Type": "application/json"},
		Configs: fastRetryConfigs(),
	})

	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts = %d, want 1: a POST without a replay header must never be repeated", got)
	}

	if res.StatCode != http.StatusTooManyRequests {
		t.Fatalf("StatCode = %d, want the provider 429", res.StatCode)
	}
}

func TestNewHttpClient_StructBodyIsEncodedAsJSONWithoutContentType(t *testing.T) {
	type payload struct {
		Amount   int    `json:"amount"`
		Currency string `json:"currency"`
	}

	// The handler runs on its own goroutine, so the body travels back over a
	// channel instead of a shared variable.
	bodies := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}

		bodies <- string(raw)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:     server.URL,
		Method:  http.MethodPost,
		Body:    payload{Amount: 1000, Currency: "IDR"},
		Configs: fastRetryConfigs(),
	})

	if res.StatCode != http.StatusOK {
		t.Fatalf("StatCode = %d: %v", res.StatCode, res.ErrMsg)
	}

	received := <-bodies

	var decoded payload
	if err := json.Unmarshal([]byte(received), &decoded); err != nil {
		t.Fatalf("body %q is not JSON: %v", received, err)
	}

	if decoded.Amount != 1000 || decoded.Currency != "IDR" {
		t.Fatalf("decoded body = %+v", decoded)
	}
}

func TestNewHttpClient_UnencodableStructFallsBackWithoutPanicking(t *testing.T) {
	bodies := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}

		bodies <- string(raw)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:     server.URL,
		Method:  http.MethodPost,
		Body:    make(chan int),
		Configs: fastRetryConfigs(),
	})

	if received := <-bodies; received == sdk_cons.EMPTY {
		t.Fatal("the request must still be sent when the body cannot be JSON encoded")
	}
}

func TestNewHttpClient_CanceledCallIsNotAnUpstreamFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Ctx:     ctx,
		Url:     server.URL,
		Method:  http.MethodGet,
		Configs: fastRetryConfigs(),
	})

	if res.StatCode != http.StatusRequestTimeout {
		t.Fatalf("StatCode = %d, want 408 for a canceled call", res.StatCode)
	}

	if res.ErrMsg == nil {
		t.Fatal("a canceled call must explain itself")
	}
}

func TestNewHttpClient_RetriesStayInsideTheBudget(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	start := time.Now()
	res := NewHttpClient(&sdk_dto.HttpClientOptions{
		Url:    server.URL,
		Method: http.MethodGet,
		Configs: sdk_dto.HttpClientConfigs{
			Timeout:      30 * time.Millisecond,
			Budget:       120 * time.Millisecond,
			RetryWaitMin: time.Millisecond,
			RetryWaitMax: 2 * time.Millisecond,
		},
	})
	elapsed := time.Since(start)

	if elapsed > 400*time.Millisecond {
		t.Fatalf("call took %s, want it bounded by the configured 120ms budget", elapsed)
	}

	if res.StatCode != http.StatusServiceUnavailable && res.StatCode != http.StatusGatewayTimeout {
		t.Fatalf("StatCode = %d, want the last upstream failure or a timeout", res.StatCode)
	}

	if got := atomic.LoadInt32(&attempts); got > defaultRetryMax+1 {
		t.Fatalf("attempts = %d, want at most %d", got, defaultRetryMax+1)
	}
}
