package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// First answer forgets the coperto (sum mismatch), second one fixes it.
const badAnswer = `{"merchant_name":"Trattoria Da Mario","merchant_legal_name":null,"country":"IT","currency":"EUR",
"date":"2026-08-14","time":"21:10","items":[
{"index":0,"kind":"product","raw_text":"SPAGHETTI CARBONARA","name":"Spaghetti carbonara","name_en":"Spaghetti carbonara","quantity":2,"unit":"pcs","unit_price":14,"total_price":28,"tax_code":null,"applies_to_index":null},
{"index":1,"kind":"product","raw_text":"ACQUA NAT 1L","name":"Acqua naturale 1L","name_en":"Still water 1L","quantity":1,"unit":"pcs","unit_price":3.5,"total_price":3.5,"tax_code":null,"applies_to_index":null}],
"subtotal":null,"tax_breakdown":[],"total":36.5,"computed_sum":31.5,"payment_method":"card","confidence":0.8,"warnings":[]}`

const goodAnswer = "```json\n" + `{"merchant_name":"Trattoria Da Mario","merchant_legal_name":null,"country":"IT","currency":"EUR",
"date":"2026-08-14","time":"21:10","items":[
{"index":0,"kind":"product","raw_text":"SPAGHETTI CARBONARA","name":"Spaghetti carbonara","name_en":"Spaghetti carbonara","quantity":2,"unit":"pcs","unit_price":14,"total_price":28,"tax_code":null,"applies_to_index":null},
{"index":1,"kind":"product","raw_text":"ACQUA NAT 1L","name":"Acqua naturale 1L","name_en":"Still water 1L","quantity":1,"unit":"pcs","unit_price":3.5,"total_price":3.5,"tax_code":null,"applies_to_index":null},
{"index":2,"kind":"cover_charge","raw_text":"COPERTO 2 x 2,50","name":"Coperto","name_en":"Cover charge","quantity":2,"unit":"person","unit_price":2.5,"total_price":5,"tax_code":null,"applies_to_index":null}],
"subtotal":null,"tax_breakdown":[],"total":36.5,"computed_sum":36.5,"payment_method":"card","confidence":0.9,"warnings":[]}` + "\n```"

func TestRetryOnSumMismatch(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request: %v", err)
		}
		n := calls.Add(1)
		content := badAnswer
		if n > 1 {
			content = goodAnswer
			if len(req.Messages) != 4 {
				t.Errorf("retry should carry feedback: got %d messages", len(req.Messages))
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 3400, "completion_tokens": 500},
		})
	}))
	defer srv.Close()

	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)))

	cfg := config{Endpoint: srv.URL, Model: "x", APIKey: "k", SchemaMode: "json_schema",
		MaxTokens: 100, Timeout: 5 * time.Second, MaxRetries: 1, PriceIn: 0.2, PriceOut: 0.88}
	res := processImage(context.Background(), srv.Client(), cfg, "r.png", buf.Bytes())

	if !res.OK || res.Attempts != 2 || len(res.Receipt.Items) != 3 {
		t.Fatalf("unexpected result: %+v issues=%v", res, res.ValidationIssues)
	}
	if res.PromptTokens != 6800 {
		t.Errorf("usage not accumulated: %d", res.PromptTokens)
	}
}

func TestValidateHUF(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cur := "HUF"
	r := &Receipt{Currency: &cur, Total: f(1505), Items: []Item{
		{Index: 0, Kind: "product", Quantity: f(0.456), UnitPrice: f(1299), TotalPrice: f(592)},
		{Index: 1, Kind: "product", Quantity: f(1), UnitPrice: f(899), TotalPrice: f(899)},
		{Index: 2, Kind: "deposit", Quantity: f(1), UnitPrice: f(50), TotalPrice: f(50)},
		{Index: 3, Kind: "rounding", TotalPrice: f(-1)},
		{Index: 4, Kind: "discount", TotalPrice: f(-35)},
	}}
	if issues := validate(r); len(issues) != 0 {
		t.Fatalf("expected clean, got %v", issues)
	}
}

func TestUpscaleSmall(t *testing.T) {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 338, 450)))
	out, mime, ok := upscaleSmall(buf.Bytes())
	if !ok || mime != "image/jpeg" {
		t.Fatalf("expected upscale, got ok=%v mime=%q", ok, mime)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Height != 1600 || cfg.Width != 1202 {
		t.Fatalf("bad output size %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	buf.Reset()
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2000, 1000)))
	if _, _, ok := upscaleSmall(buf.Bytes()); ok {
		t.Fatal("large image should be left alone")
	}
}

func TestHedgePrefersValidAnswer(t *testing.T) {
	empty := `{"merchant_name":"X","merchant_legal_name":null,"country":"HU","currency":"HUF","date":null,"time":null,
"items":[],"subtotal":null,"tax_breakdown":[],"total":7380,"computed_sum":0,"payment_method":null,"confidence":0.5,"warnings":[]}`
	good := `{"merchant_name":"X","merchant_legal_name":null,"country":"HU","currency":"HUF","date":null,"time":null,
"items":[{"index":0,"kind":"product","raw_text":"FISH","name":"Fish","name_en":null,"quantity":1,"unit":null,"unit_price":7380,"total_price":7380,"tax_code":null,"applies_to_index":null,"likely_shared":false}],
"subtotal":null,"tax_breakdown":[],"total":7380,"computed_sum":7380,"payment_method":null,"confidence":0.9,"warnings":[]}`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := empty
		if calls.Add(1) == 2 {
			time.Sleep(50 * time.Millisecond) // the slower request has the right answer
			content = good
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 10},
		})
	}))
	defer srv.Close()

	cfg := config{Endpoint: srv.URL, Model: "x", APIKey: "k", MaxTokens: 100, Timeout: 5 * time.Second, MaxRetries: 1, Hedge: 2}
	res := processImage(context.Background(), srv.Client(), cfg, "r.png", tinyPNG())
	if !res.OK || res.Attempts != 1 || len(res.Receipt.Items) != 1 {
		t.Fatalf("hedge should pick the valid answer without a retry: attempts=%d issues=%v", res.Attempts, res.ValidationIssues)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 parallel calls, got %d", calls.Load())
	}
}

func tinyPNG() []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return buf.Bytes()
}
