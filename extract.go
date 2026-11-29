// Receipt extraction: send a receipt photo to a vision LLM served via an
// OpenAI-compatible chat completions API (default: DeepInfra,
// Qwen3-VL-235B), validate the arithmetic and retry once with feedback.
// Adapted from the receiptdemo CLI.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
)

//go:embed receipt_system_prompt.md
var systemPrompt string

//go:embed receipt_schema.json
var schemaJSON []byte

// ---------- receipt model (mirrors receipt_schema.json) ----------

type Item struct {
	Index          int      `json:"index"`
	Kind           string   `json:"kind"`
	RawText        string   `json:"raw_text"`
	Name           string   `json:"name"`
	NameEN         *string  `json:"name_en"`
	Quantity       *float64 `json:"quantity"`
	Unit           *string  `json:"unit"`
	UnitPrice      *float64 `json:"unit_price"`
	TotalPrice     *float64 `json:"total_price"`
	TaxCode        *string  `json:"tax_code"`
	AppliesToIndex *int     `json:"applies_to_index"`
	LikelyShared   bool     `json:"likely_shared"`
}

type TaxLine struct {
	TaxCode     *string  `json:"tax_code"`
	RatePercent *float64 `json:"rate_percent"`
	Net         *float64 `json:"net"`
	Tax         *float64 `json:"tax"`
	Gross       *float64 `json:"gross"`
}

type Receipt struct {
	MerchantName      *string   `json:"merchant_name"`
	MerchantLegalName *string   `json:"merchant_legal_name"`
	Country           *string   `json:"country"`
	Currency          *string   `json:"currency"`
	Date              *string   `json:"date"`
	Time              *string   `json:"time"`
	Items             []Item    `json:"items"`
	Subtotal          *float64  `json:"subtotal"`
	TaxBreakdown      []TaxLine `json:"tax_breakdown"`
	Total             *float64  `json:"total"`
	ComputedSum       *float64  `json:"computed_sum"`
	PaymentMethod     *string   `json:"payment_method"`
	Confidence        float64   `json:"confidence"`
	Warnings          []string  `json:"warnings"`
}

// ---------- OpenAI-compatible API types ----------

type imageURL struct {
	URL string `json:"url"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []contentPart
}

type chatRequest struct {
	Model          string    `json:"model"`
	Messages       []message `json:"messages"`
	Temperature    float64   `json:"temperature"`
	MaxTokens      int       `json:"max_tokens"`
	ResponseFormat any       `json:"response_format,omitempty"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage usage `json:"usage"`
}

// ---------- config ----------

type config struct {
	Endpoint   string
	Model      string
	APIKey     string
	SchemaMode string // json_schema | json_object | none
	MaxTokens  int
	Timeout    time.Duration
	MaxRetries int // validation-feedback retries
	Hedge      int // parallel requests on the first attempt
	PriceIn    float64
	PriceOut   float64
}

// ---------- result ----------

type Result struct {
	File             string   `json:"file"`
	OK               bool     `json:"ok"`
	Error            string   `json:"error,omitempty"`
	Receipt          *Receipt `json:"receipt,omitempty"`
	ValidationIssues []string `json:"validation_issues"`
	Attempts         int      `json:"attempts"`
	PromptTokens     int      `json:"prompt_tokens"`
	CompletionTokens int      `json:"completion_tokens"`
	CostUSD          float64  `json:"cost_usd"`
	LatencyMS        int64    `json:"latency_ms"`
}

// ---------- pipeline ----------

// processImage runs the extraction pipeline on one image. name is only used
// for logging and the result's File field.
func processImage(ctx context.Context, client *http.Client, cfg config, name string, img []byte) (res Result) {
	start := time.Now()
	res = Result{File: name, ValidationIssues: []string{}}
	defer func() { res.LatencyMS = time.Since(start).Milliseconds() }()

	mime := http.DetectContentType(img)
	if !strings.HasPrefix(mime, "image/") {
		res.Error = "not an image: " + mime
		return res
	}
	if up, upMime, ok := upscaleSmall(img); ok {
		slog.Info("upscaled small image", "file", name, "from_bytes", len(img), "to_bytes", len(up))
		img, mime = up, upMime
	}
	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)

	msgs := []message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: []contentPart{
			{Type: "image_url", ImageURL: &imageURL{URL: dataURL}},
			{Type: "text", Text: "Extract this receipt."},
		}},
	}

	var best *Receipt
	var bestIssues []string
	for attempt := 0; attempt <= cfg.MaxRetries; attempt++ {
		res.Attempts++
		// The first attempt is hedged: several identical requests race and the
		// first one that validates wins. This cuts tail latency and works
		// around the model sometimes returning no items at all.
		n := 1
		if attempt == 0 {
			n = max(1, cfg.Hedge)
		}
		c := raceModel(ctx, client, cfg, msgs, n)
		res.PromptTokens += c.u.PromptTokens
		res.CompletionTokens += c.u.CompletionTokens
		if c.err != nil {
			res.Error = c.err.Error()
			slog.Error("model call failed", "file", name, "attempt", res.Attempts, "err", c.err)
			break
		}
		issues := c.issues
		if c.rec != nil && (best == nil || len(issues) < len(bestIssues)) {
			best, bestIssues = c.rec, issues
		}
		slog.Info("attempt done", "file", name, "attempt", res.Attempts, "parallel", n,
			"issue_count", len(issues), "issues", issues,
			"prompt_tokens", c.u.PromptTokens, "completion_tokens", c.u.CompletionTokens,
			"elapsed_ms", time.Since(start).Milliseconds())

		if len(issues) == 0 {
			break
		}
		// Feed the problems back once. The model is told not to fudge numbers:
		// if the printed receipt really doesn't add up, it should say so.
		msgs = append(msgs,
			message{Role: "assistant", Content: c.content},
			message{Role: "user", Content: "Automatic validation of your output found these problems:\n- " +
				strings.Join(issues, "\n- ") +
				"\nRe-read the image carefully (missed lines, merged quantity lines, wrong decimal separator, " +
				"subtotal/tax/payment lines wrongly included as items, missing discount/deposit/service lines) " +
				"and return the full corrected JSON. Do NOT change values to force a match: if the printed " +
				"receipt genuinely doesn't add up, keep the printed values and explain it in warnings."},
		)
	}

	res.CostUSD = (float64(res.PromptTokens)*cfg.PriceIn + float64(res.CompletionTokens)*cfg.PriceOut) / 1e6
	if best != nil {
		res.Receipt = best
		res.ValidationIssues = bestIssues
		res.OK = len(bestIssues) == 0
		res.Error = "" // a later transport error shouldn't hide a usable result
	}
	return res
}

type candidate struct {
	content string
	u       usage // summed over all requests that finished
	err     error
	rec     *Receipt
	issues  []string
}

// raceModel sends n identical requests in parallel. It returns as soon as one
// passes validation (cancelling the rest), otherwise the best of all of them.
func raceModel(ctx context.Context, client *http.Client, cfg config, msgs []message, n int) candidate {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan candidate, n)
	for i := 0; i < n; i++ {
		go func() {
			var c candidate
			c.content, c.u, c.err = callModel(ctx, client, cfg, msgs)
			if c.err == nil {
				rec, perr := parseReceipt(c.content)
				if perr != nil {
					c.issues = []string{"invalid JSON: " + perr.Error()}
				} else {
					c.rec, c.issues = rec, validate(rec)
				}
			}
			ch <- c
		}()
	}
	var best *candidate
	var total usage
	var lastErr error
	for i := 0; i < n; i++ {
		c := <-ch
		total.PromptTokens += c.u.PromptTokens
		total.CompletionTokens += c.u.CompletionTokens
		if c.err != nil {
			lastErr = c.err
			continue
		}
		better := best == nil ||
			(c.rec != nil && best.rec == nil) ||
			(c.rec != nil && len(c.issues) < len(best.issues))
		if better {
			cc := c
			best = &cc
		}
		if c.rec != nil && len(c.issues) == 0 {
			break
		}
	}
	if best == nil {
		return candidate{u: total, err: lastErr}
	}
	best.u = total
	return *best
}

func callModel(ctx context.Context, client *http.Client, cfg config, msgs []message) (string, usage, error) {
	req := chatRequest{
		Model:       cfg.Model,
		Messages:    msgs,
		Temperature: 0,
		MaxTokens:   cfg.MaxTokens,
	}
	switch cfg.SchemaMode {
	case "json_schema":
		req.ResponseFormat = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "receipt",
				"strict": true,
				"schema": json.RawMessage(schemaJSON),
			},
		}
	case "json_object":
		req.ResponseFormat = map[string]any{"type": "json_object"}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", usage{}, err
	}

	// Transport-level retries for 429 / 5xx / network errors.
	var lastErr error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-time.After(time.Duration(1<<try) * time.Second):
			case <-ctx.Done():
				return "", usage{}, ctx.Err()
			}
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
		if err != nil {
			return "", usage{}, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)

		resp, err := client.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return "", usage{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()

		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 500))
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "", usage{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 500))
		}
		var cr chatResponse
		if err := json.Unmarshal(raw, &cr); err != nil {
			return "", usage{}, fmt.Errorf("decode response: %w", err)
		}
		if len(cr.Choices) == 0 {
			return "", cr.Usage, errors.New("no choices in response")
		}
		if cr.Choices[0].FinishReason == "length" {
			return "", cr.Usage, errors.New("output truncated (finish_reason=length), raise -max-tokens")
		}
		return cr.Choices[0].Message.Content, cr.Usage, nil
	}
	return "", usage{}, lastErr
}

func parseReceipt(content string) (*Receipt, error) {
	s := strings.TrimSpace(content)
	// Tolerate ```json fences when running without schema enforcement.
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	var r Receipt
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// ---------- validation ----------

// Currencies without minor units in everyday use.
var zeroDecimal = map[string]bool{
	"HUF": true, "JPY": true, "KRW": true, "ISK": true, "CLP": true,
	"IDR": true, "VND": true, "PYG": true, "UGX": true, "XOF": true, "XAF": true,
}

func minorUnit(currency *string) float64 {
	if currency != nil && zeroDecimal[strings.ToUpper(*currency)] {
		return 1
	}
	return 0.01
}

var negativeKinds = map[string]bool{"discount": true, "deposit_return": true}

func validate(r *Receipt) []string {
	var issues []string
	unit := minorUnit(r.Currency)

	if r.Total == nil {
		if len(r.Items) > 0 {
			issues = append(issues, "total is null although items were extracted")
		}
		return issues
	}

	if len(r.Items) == 0 {
		issues = append(issues, fmt.Sprintf("items is empty although the total %.2f was read: transcribe every purchased line, even if the text is small or blurry", *r.Total))
	}
	sum := 0.0
	for _, it := range r.Items {
		if it.TotalPrice == nil {
			issues = append(issues, fmt.Sprintf("item %d (%q) has null total_price", it.Index, it.RawText))
			continue
		}
		tp := *it.TotalPrice
		sum += tp

		if negativeKinds[it.Kind] && tp > 0 {
			issues = append(issues, fmt.Sprintf("item %d (%q) is %s but has positive price %.2f", it.Index, it.RawText, it.Kind, tp))
		}
		if it.Kind == "product" && tp < 0 {
			issues = append(issues, fmt.Sprintf("item %d (%q) is a product with negative price %.2f", it.Index, it.RawText, tp))
		}
		// quantity × unit_price ≈ total_price (1 minor unit slack for per-line rounding)
		if it.Quantity != nil && it.UnitPrice != nil {
			exp := *it.Quantity * *it.UnitPrice
			if math.Abs(exp-tp) > unit+1e-9 {
				issues = append(issues, fmt.Sprintf("item %d (%q): %g × %g = %.2f, but total_price is %.2f",
					it.Index, it.RawText, *it.Quantity, *it.UnitPrice, exp, tp))
			}
		}
	}

	if diff := sum - *r.Total; math.Abs(diff) > unit/2+1e-9 {
		issues = append(issues, fmt.Sprintf("sum of items is %.2f but total is %.2f (diff %+.2f)", sum, *r.Total, diff))
	}
	return issues
}

// ---------- helpers ----------

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
