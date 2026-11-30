package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The model answers in a compact line format instead of JSON (see "Output
// format" at the end of receipt_system_prompt.md):
//
//	ITEMS
//	kind | name | name_en | quantity | unit | unit_price | total_price | applies_to | shared
//	product | Spaghetti carbonara | Spaghetti carbonara | 2 | pcs | 14 | 28 | - | 0
//	META {"merchant_name": "...", ..., "total": 31, ...}
//	END
//
// Why not JSON: with a strict JSON schema (and also with plain json_object
// mode), Qwen3-VL on DeepInfra often returns "items": [] for long receipts,
// even from a perfect text transcript, while claiming every line is legible.
// In plain line form it transcribes every line. It's also about 4x fewer
// output tokens per item, so it's faster and cheaper.
//
// parseReceipt converts the answer into the Receipt struct, which is what the
// API returns to the browser (documented by receipt_schema.json).

const itemColumns = 9

var validKinds = map[string]bool{
	"product": true, "discount": true, "deposit": true, "deposit_return": true, "cover_charge": true,
	"service_charge": true, "tip": true, "tax": true, "fee": true, "rounding": true,
}

type metaLine struct {
	MerchantName      *string  `json:"merchant_name"`
	MerchantLegalName *string  `json:"merchant_legal_name"`
	Country           *string  `json:"country"`
	Currency          *string  `json:"currency"`
	Date              *string  `json:"date"`
	Time              *string  `json:"time"`
	Subtotal          *float64 `json:"subtotal"`
	Total             *float64 `json:"total"`
	PaymentMethod     *string  `json:"payment_method"`
	Confidence        float64  `json:"confidence"`
	Warnings          []string `json:"warnings"`
}

func parseReceipt(content string) (*Receipt, error) {
	var (
		items     []Item
		meta      *metaLine
		inItems   bool
		badRows   []string
		sawHeader bool
	)
	for _, raw := range strings.Split(content, "\n") {
		ln := strings.TrimSpace(raw)
		switch {
		case ln == "" || strings.HasPrefix(ln, "```"):
			continue
		case strings.EqualFold(ln, "ITEMS"):
			inItems, sawHeader = true, true
			continue
		case strings.HasPrefix(ln, "META"):
			var m metaLine
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(ln, "META"))), &m); err != nil {
				return nil, fmt.Errorf("META line is not valid JSON: %v", err)
			}
			meta = &m
			inItems = false
			continue
		case strings.EqualFold(ln, "END"):
			inItems = false
			continue
		}
		if !inItems || !strings.Contains(ln, "|") {
			continue
		}
		f := splitRow(ln)
		if strings.EqualFold(f[0], "kind") { // column header
			continue
		}
		it, err := parseItem(f, len(items))
		if err != nil {
			badRows = append(badRows, fmt.Sprintf("%q: %v", truncate(ln, 80), err))
			continue
		}
		items = append(items, it)
	}
	if !sawHeader && meta == nil {
		return nil, errors.New("answer is not in the requested ITEMS/META line format")
	}
	if meta == nil {
		return nil, errors.New("the META line is missing (the answer may have been cut off)")
	}
	if len(badRows) > 0 {
		return nil, fmt.Errorf("%d item line(s) could not be parsed, e.g. %s", len(badRows), badRows[0])
	}

	sum := 0.0
	for _, it := range items {
		if it.TotalPrice != nil {
			sum += *it.TotalPrice
		}
	}
	sum = math.Round(sum*100) / 100
	r := &Receipt{
		MerchantName: meta.MerchantName, MerchantLegalName: meta.MerchantLegalName,
		Country: meta.Country, Currency: meta.Currency, Date: meta.Date, Time: meta.Time,
		Items: items, Subtotal: meta.Subtotal, TaxBreakdown: []TaxLine{},
		Total: meta.Total, ComputedSum: &sum, PaymentMethod: meta.PaymentMethod,
		Confidence: meta.Confidence, Warnings: meta.Warnings,
	}
	if r.Items == nil {
		r.Items = []Item{}
	}
	if r.Warnings == nil {
		r.Warnings = []string{}
	}
	return r, nil
}

// splitRow splits on "|" and trims. If a name contained a stray "|", the
// extra pieces are glued back into the name column.
func splitRow(ln string) []string {
	ln = strings.Trim(ln, "| ")
	parts := strings.Split(ln, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) > itemColumns {
		extra := len(parts) - itemColumns
		name := strings.Join(parts[1:2+extra], " | ")
		parts = append([]string{parts[0], name}, parts[2+extra:]...)
	}
	return parts
}

func parseItem(f []string, index int) (Item, error) {
	if len(f) != itemColumns {
		return Item{}, fmt.Errorf("expected %d columns, got %d", itemColumns, len(f))
	}
	kind := strings.ToLower(f[0])
	if !validKinds[kind] {
		return Item{}, fmt.Errorf("unknown kind %q", f[0])
	}
	name := f[1]
	if name == "" || name == "-" {
		return Item{}, errors.New("empty name")
	}
	it := Item{Index: index, Kind: kind, RawText: name, Name: name}
	it.NameEN = optStr(f[2])
	var err error
	if it.Quantity, err = optNum(f[3]); err != nil {
		return Item{}, fmt.Errorf("quantity: %v", err)
	}
	it.Unit = optStr(f[4])
	if it.UnitPrice, err = optNum(f[5]); err != nil {
		return Item{}, fmt.Errorf("unit_price: %v", err)
	}
	if it.TotalPrice, err = optNum(f[6]); err != nil {
		return Item{}, fmt.Errorf("total_price: %v", err)
	}
	if v := strings.TrimSpace(f[7]); v != "" && v != "-" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Item{}, fmt.Errorf("applies_to: %q is not a line number", v)
		}
		it.AppliesToIndex = &n
	}
	switch strings.ToLower(f[8]) {
	case "1", "true", "yes", "y":
		it.LikelyShared = true
	}
	return it, nil
}

func optStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || strings.EqualFold(s, "null") {
		return nil
	}
	return &s
}

// optNum parses a number, tolerating thousands separators ("1 145",
// "1,145.50") and a decimal comma ("2,294") even though the prompt asks for
// plain numbers.
func optNum(s string) (*float64, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || strings.EqualFold(s, "null") {
		return nil, nil
	}
	s = strings.NewReplacer(" ", "", " ", "", " ", "").Replace(s)
	if strings.Contains(s, ",") {
		if strings.Contains(s, ".") {
			s = strings.ReplaceAll(s, ",", "") // 1,145.50
		} else {
			s = strings.ReplaceAll(s, ",", ".") // 2,294
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, fmt.Errorf("%q is not a number", s)
	}
	return &v, nil
}
