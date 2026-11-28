package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureKey = "PRIVATE_TEST_KEY"
const fixtureText = "PRIVATE_SYNTHETIC_INPUT"

func mockResponse(t *testing.T, model string, dim int, usage bool) []byte {
	t.Helper()
	a, b := make([]float32, dim), make([]float32, dim)
	a[0], b[0] = 1, 2
	obj := map[string]any{"model": model, "data": []any{map[string]any{"index": 1, "embedding": b}, map[string]any{"index": 0, "embedding": a}}}
	if usage {
		obj["usage"] = map[string]int{"prompt_tokens": 7, "total_tokens": 7}
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRequestAndOrdering(t *testing.T) {
	for _, model := range []string{"embeddinggemma", "text-embedding-3-small", "text-embedding-3-large", "text-embedding-3-small-custom"} {
		t.Run(model, func(t *testing.T) {
			managed := model == "text-embedding-3-small" || model == "text-embedding-3-large"
			expected := fmt.Sprintf(`{"input":["%s","second"],"model":"%s"}`, fixtureText, model)
			if managed {
				expected = strings.TrimSuffix(expected, "}") + `,"dimensions":768,"encoding_format":"float"}`
			}
			raw := mockResponse(t, model, 768, managed)
			if !managed { // Legacy responses need not return model or usage.
				var obj map[string]any
				if err := json.Unmarshal(raw, &obj); err != nil {
					t.Fatal(err)
				}
				delete(obj, "model")
				raw, _ = json.Marshal(obj)
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != expected || r.URL.Path != "/v1/embeddings" || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "Bearer "+fixtureKey {
					t.Error("unexpected request contract")
				}
				_, _ = w.Write(raw)
			}))
			defer srv.Close()
			c := NewClient(srv.URL+"/v1/", fixtureKey, model, 768)
			got, err := c.Embed(context.Background(), []string{fixtureText, "second"})
			wantA, wantB := make([]float32, 768), make([]float32, 768)
			wantA[0], wantB[0] = 1, 2
			if err != nil || !reflect.DeepEqual(got, [][]float32{wantA, wantB}) || c.Dim() != 768 || calls.Load() != 1 {
				t.Fatalf("ordering/dimension/request count failed: %v", err)
			}
		})
	}
}

func TestMalformedResponses(t *testing.T) {
	cases := map[string]string{
		"missing index":   `[{"embedding":[1,2,3]}]`,
		"null index":      `[{"index":null,"embedding":[1,2,3]}]`,
		"negative index":  `[{"index":-1,"embedding":[1,2,3]}]`,
		"out of range":    `[{"index":1,"embedding":[1,2,3]}]`,
		"duplicate index": `[{"index":0,"embedding":[1,2,3]},{"index":0,"embedding":[1,2,3]}]`,
		"empty data":      `[]`,
		"null data":       `null`,
		"short vector":    `[{"index":0,"embedding":[1,2]}]`,
		"long vector":     `[{"index":0,"embedding":[1,2,3,4]}]`,
		"null vector":     `[{"index":0,"embedding":null}]`,
		"null value":      `[{"index":0,"embedding":[1,null,3]}]`,
		"overflow":        `[{"index":0,"embedding":[1,1e100,3]}]`,
		"nonfinite":       `[{"index":0,"embedding":[1,NaN,3]}]`,
		"infinite":        `[{"index":0,"embedding":[1,Infinity,3]}]`,
		"base64":          `[{"index":0,"embedding":"AAAA"}]`,
		"wrong type":      `[{"index":0,"embedding":[1,"2",3]}]`,
	}
	for _, model := range []string{"embeddinggemma", "text-embedding-3-small"} {
		for name, data := range cases {
			t.Run(model+"/"+name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"model":%q,"data":%s}`, model, data) }))
				defer srv.Close()
				input := []string{"a"}
				if name == "duplicate index" {
					input = append(input, "b")
				}
				got, err := NewClient(srv.URL, "", model, 3).Embed(context.Background(), input)
				requireFailure(t, got, err, FailureResponse, 0)
			})
		}
	}
}

func requireFailure(t *testing.T, got [][]float32, err error, kind FailureKind, status int) {
	t.Helper()
	var failure *Failure
	if got != nil || !errors.As(err, &failure) || failure.Kind != kind || failure.HTTPStatus != status {
		t.Fatalf("expected typed failure %s/%d, got %v", kind, status, err)
	}
	for _, secret := range []string{fixtureKey, fixtureText, "PRIVATE_PROVIDER_DETAIL", "http://"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("unredacted error")
		}
	}
}

func TestManagedResponseIdentityAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name, body, receipt string
		fail                bool
	}{
		{"usage present", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`, "usage=reported prompt_tokens=7 total_tokens=7", false},
		{"usage absent", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}]}`, "usage=unknown", false},
		{"usage zero", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":0,"total_tokens":0}}`, "usage=reported prompt_tokens=0 total_tokens=0", false},
		{"usage null", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":null}`, "usage=unknown", false},
		{"usage negative", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":-1,"total_tokens":3}}`, "usage=invalid", true},
		{"usage partial", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":1}}`, "usage=invalid", true},
		{"usage inconsistent", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":8,"total_tokens":7}}`, "usage=invalid", true},
		{"wrong model", `{"model":"text-embedding-3-large","data":[{"index":0,"embedding":[1,2,3]}]}`, "usage=unknown", true},
		{"missing model", `{"data":[{"index":0,"embedding":[1,2,3]}]}`, "usage=unknown", true},
		{"invalid vector billed", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`, "usage=reported prompt_tokens=7 total_tokens=7", true},
		{"trailing json", `{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1,2,3]}]} {}`, "usage=unknown", true},
		{"provider error", `{"error":{"message":"PRIVATE_PROVIDER_DETAIL"}}`, "usage=unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := log.Writer()
			log.SetOutput(&buf)
			defer log.SetOutput(old)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer srv.Close()
			got, err := NewClient(srv.URL, fixtureKey, "text-embedding-3-small", 3).Embed(context.Background(), []string{fixtureText})
			outcome := "outcome=ok"
			if tc.fail {
				requireFailure(t, got, err, FailureResponse, 0)
				outcome = "outcome=failed"
			} else if err != nil || !reflect.DeepEqual(got, [][]float32{{1, 2, 3}}) {
				t.Fatal("valid response rejected", err)
			}
			receipt := buf.String()
			if !strings.Contains(receipt, tc.receipt) || !strings.Contains(receipt, outcome) || strings.Count(receipt, "mempalace_embedding_trace") != 1 {
				t.Fatal("wrong usage receipt")
			}
			for _, secret := range []string{fixtureKey, fixtureText, "PRIVATE_PROVIDER_DETAIL", srv.URL} {
				if strings.Contains(receipt, secret) {
					t.Fatal("receipt leaked private detail")
				}
			}
		})
	}
}

func TestManagedInputBounds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	for _, tc := range []struct {
		model  string
		dim    int
		inputs []string
	}{
		{"text-embedding-3-small", 0, []string{"a"}},
		{"text-embedding-3-small", 1537, []string{"a"}},
		{"text-embedding-3-large", 3073, []string{"a"}},
		{"text-embedding-3-small", 768, nil},
		{"text-embedding-3-small", 768, []string{""}},
		{"text-embedding-3-small", 768, make([]string, 2049)},
	} {
		got, err := NewClient(srv.URL, "", tc.model, tc.dim).Embed(context.Background(), tc.inputs)
		requireFailure(t, got, err, FailureResponse, 0)
	}
	if calls.Load() != 0 {
		t.Fatal("invalid input reached transport")
	}
}

func TestHTTPStatusAndNoRetry(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 500, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"PRIVATE_PROVIDER_DETAIL"}}`)
			}))
			defer srv.Close()
			got, err := NewClient(srv.URL, fixtureKey, "text-embedding-3-small", 768).Embed(context.Background(), []string{fixtureText})
			requireFailure(t, got, err, FailureHTTPStatus, status)
			if calls.Load() != 1 {
				t.Fatal("unexpected retry")
			}
		})
	}
}

func TestManagedNoRedirect(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, fixtureKey, "text-embedding-3-small", 768).Embed(context.Background(), []string{fixtureText})
	requireFailure(t, got, err, FailureHTTPStatus, 307)
	if redirected.Load() != 0 {
		t.Fatal("managed request redirected")
	}
}

func TestDeadlineAndCancellation(t *testing.T) {
	for _, mode := range []string{"caller deadline", "client timeout", "caller canceled"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
			defer srv.Close()
			c := NewClient(srv.URL, "", "text-embedding-3-small", 768)
			ctx := context.Background()
			var cancel context.CancelFunc = func() {}
			want := context.DeadlineExceeded
			switch mode {
			case "caller deadline":
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			case "client timeout":
				c.http.Timeout = 50 * time.Millisecond
			case "caller canceled":
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				want = context.Canceled
			}
			defer cancel()
			got, err := c.Embed(ctx, []string{"a"})
			requireFailure(t, got, err, FailureTransport, 0)
			if !errors.Is(err, want) {
				t.Fatal("cancellation identity lost")
			}
		})
	}
}
