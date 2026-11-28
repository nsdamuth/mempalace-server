// Package embed provides an OpenAI-compatible HTTP embedding client.
// Compatible with: OpenAI API, Ollama (/v1/embeddings), LM Studio, LocalAI.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
)

// Client calls a /v1/embeddings endpoint and returns float32 vectors.
type Client struct {
	url           string
	apiKey        string
	model         string
	dim           int
	managedMaxDim int
	http          *http.Client
}

func NewClient(apiURL, apiKey, model string, dim int) *Client {
	c := &Client{
		url:    strings.TrimRight(apiURL, "/") + "/embeddings",
		apiKey: apiKey,
		model:  model,
		dim:    dim,
		http:   &http.Client{Timeout: 30 * time.Second},
	}
	// Exact model selection opts into the dimensions/float request contract.
	// All other models retain the legacy request payload.
	switch model {
	case "text-embedding-3-small":
		c.managedMaxDim = 1536
	case "text-embedding-3-large":
		c.managedMaxDim = 3072
	}
	if c.managedMaxDim != 0 {
		// Do not forward a managed request (or its credential) on redirects.
		c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

type embedReq struct {
	Input          []string `json:"input"`
	Model          string   `json:"model"`
	Dimensions     int      `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

type embedResp struct {
	Data []struct {
		Embedding []*float32 `json:"embedding"`
		Index     *int       `json:"index"`
	} `json:"data"`
	Model string          `json:"model"`
	Usage json.RawMessage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type embedUsage struct {
	PromptTokens *int64 `json:"prompt_tokens"`
	TotalTokens  *int64 `json:"total_tokens"`
}

// Embed returns one embedding vector per input text, preserving input order.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	managed := c.managedMaxDim != 0
	payload := embedReq{Input: texts, Model: c.model}
	if managed {
		if c.dim < 1 || c.dim > c.managedMaxDim || len(texts) < 1 || len(texts) > 2048 {
			return nil, &Failure{Kind: FailureResponse}
		}
		for _, text := range texts {
			if text == "" {
				return nil, &Failure{Kind: FailureResponse}
			}
		}
		payload.Dimensions = c.dim
		payload.EncodingFormat = "float"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &Failure{Kind: FailureResponse}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, &Failure{Kind: FailureTransport}
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	// One bounded, content-free receipt per managed HTTP attempt. Missing usage
	// is unknown, never zero; provider-reported usage is not invoice settlement.
	started := time.Now()
	outcome, usageState := "failed", "unknown"
	status := 0
	var usage embedUsage
	if managed {
		defer func() {
			if usageState == "reported" {
				log.Printf("mempalace_embedding_trace model=%s dimensions=%d inputs=%d outcome=%s http_status=%d elapsed_ms=%d usage=reported prompt_tokens=%d total_tokens=%d", c.model, c.dim, len(texts), outcome, status, time.Since(started).Milliseconds(), *usage.PromptTokens, *usage.TotalTokens)
			} else {
				log.Printf("mempalace_embedding_trace model=%s dimensions=%d inputs=%d outcome=%s http_status=%d elapsed_ms=%d usage=%s", c.model, c.dim, len(texts), outcome, status, time.Since(started).Milliseconds(), usageState)
			}
		}()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &Failure{Kind: FailureTransport, Cause: err}
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	if status != http.StatusOK {
		return nil, &Failure{Kind: FailureHTTPStatus, HTTPStatus: status}
	}

	var result embedResp
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&result); err != nil {
		return nil, &Failure{Kind: FailureResponse, Cause: err}
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, &Failure{Kind: FailureResponse}
	}
	if result.Error != nil {
		return nil, &Failure{Kind: FailureResponse}
	}
	if managed {
		if result.Model != c.model {
			return nil, &Failure{Kind: FailureResponse}
		}
		if len(result.Usage) != 0 && string(result.Usage) != "null" {
			if err := json.Unmarshal(result.Usage, &usage); err != nil || usage.PromptTokens == nil || usage.TotalTokens == nil || *usage.PromptTokens < 0 || *usage.TotalTokens < *usage.PromptTokens {
				usageState = "invalid"
				return nil, &Failure{Kind: FailureResponse}
			}
			usageState = "reported"
		}
	}
	if len(result.Data) != len(texts) {
		return nil, &Failure{Kind: FailureResponse}
	}

	// Populate by explicit index: cardinality alone does not prove a bijection.
	out := make([][]float32, len(texts))
	for _, d := range result.Data {
		if d.Index == nil || *d.Index < 0 || *d.Index >= len(out) || out[*d.Index] != nil || len(d.Embedding) != c.dim || c.dim < 1 {
			return nil, &Failure{Kind: FailureResponse}
		}
		vec := make([]float32, c.dim)
		for i, v := range d.Embedding {
			if v == nil || math.IsNaN(float64(*v)) || math.IsInf(float64(*v), 0) {
				return nil, &Failure{Kind: FailureResponse}
			}
			vec[i] = *v
		}
		out[*d.Index] = vec
	}
	outcome = "ok"
	return out, nil
}

// EmbedOne embeds a single text.
func (c *Client) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	vecs, err := c.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// Dim returns the configured embedding dimension.
func (c *Client) Dim() int { return c.dim }
