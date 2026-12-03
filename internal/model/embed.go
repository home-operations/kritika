package model

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/packages/param"

	"github.com/home-operations/kritika/internal/textcut"
	"github.com/home-operations/kritika/internal/tuning"
)

// OpenAIEmbedder is an Embedder over any OpenAI-compatible embeddings
// endpoint, OpenRouter included.
type OpenAIEmbedder struct {
	client openai.Client
	model  string
	dims   int64
	// MaxBatch, MaxBatchChars and MaxItemChars bound one request. Servers
	// differ widely in what they accept.
	MaxBatch, MaxBatchChars, MaxItemChars int
}

// NewOpenAIEmbedder builds an embedder. dims is sent to the server so the
// vectors match the table. Models that ignore it return their native size,
// and the caller must make sure that the size is right.
func NewOpenAIEmbedder(baseURL, apiKey, model string, dims int) *OpenAIEmbedder {
	t := tuning.Get().Model
	opts := append(withoutEnvironment(), option.WithBaseURL(withoutUserinfo(baseURL)),
		option.WithHTTPClient(bearerClient(nil, baseURL, apiKey)), option.WithHeader("User-Agent", userAgent()),
		option.WithRequestTimeout(t.EmbedTimeout))
	for k, v := range attribution {
		opts = append(opts, option.WithHeader(k, v))
	}
	return &OpenAIEmbedder{
		client: openai.NewClient(opts...), model: model, dims: int64(dims),
		MaxBatch: t.DefaultEmbedMaxBatch, MaxBatchChars: t.DefaultEmbedMaxBatchChars, MaxItemChars: t.DefaultEmbedMaxItemChars,
	}
}

// Embed implements Embedder. It splits inputs into batches that respect the
// limits. It truncates over-long items rather than failing the batch, each to
// the lower of MaxItemChars and MaxBatchChars, since a batch of one item must
// fit MaxBatchChars too.
func (e *OpenAIEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, int64, error) {
	out := make([][]float32, 0, len(inputs))
	itemCap := min(e.MaxItemChars, e.MaxBatchChars)
	var tokens int64
	for start := 0; start < len(inputs); {
		end, chars := start, 0
		for end < len(inputs) && end-start < e.MaxBatch {
			item := min(len(inputs[end]), itemCap)
			if end > start && chars+item > e.MaxBatchChars {
				break
			}
			chars += item
			end++
		}
		batch := make([]string, 0, end-start)
		for _, s := range inputs[start:end] {
			batch = append(batch, textcut.Prefix(s, itemCap))
		}
		params := openai.EmbeddingNewParams{
			Input: openai.EmbeddingNewParamsInputUnion{OfArrayOfStrings: batch},
			Model: e.model,
		}
		if e.dims > 0 {
			params.Dimensions = param.NewOpt(e.dims)
		}
		resp, err := e.client.Embeddings.New(ctx, params)
		if err != nil {
			return nil, tokens, fmt.Errorf("model: embed batch %d..%d: %w", start, end, openAIError(err))
		}
		tokens += resp.Usage.PromptTokens
		if len(resp.Data) != len(batch) {
			return nil, tokens, fmt.Errorf("model: embed returned %d vectors for %d inputs", len(resp.Data), len(batch))
		}
		vectors := make([][]float32, len(batch))
		// Positional fallback is unambiguous only when every index is omitted.
		positional := resp.Data[0].JSON.Index.Raw() == ""
		for i, d := range resp.Data {
			index := d.Index
			if positional && d.JSON.Index.Raw() == "" {
				index = int64(i)
			} else if positional || !d.JSON.Index.Valid() {
				return nil, tokens, errors.New("model: embed returned mixed or invalid index fields")
			}
			if index < 0 || index >= int64(len(batch)) || vectors[index] != nil {
				return nil, tokens, fmt.Errorf("model: embed returned invalid or duplicate index %d", index)
			}
			floats := d.Embedding.OfFloatArray
			if len(floats) == 0 {
				return nil, tokens, fmt.Errorf("model: %s returned an embedding that is not an array of floats", e.model)
			}
			v := make([]float32, len(floats))
			for i, f := range floats {
				v[i] = float32(f)
			}
			if e.dims > 0 && int64(len(v)) != e.dims {
				return nil, tokens, fmt.Errorf("model: %s returned %d dimensions, configured %d", e.model, len(v), e.dims)
			}
			vectors[index] = v
		}
		out = append(out, vectors...)
		start = end
	}
	return out, tokens, nil
}

// VectorLiteral renders a vector the way pgvector parses it: "[1,2,3]".
func VectorLiteral(v []float32) string {
	var b strings.Builder
	b.Grow(len(v)*10 + 2)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
