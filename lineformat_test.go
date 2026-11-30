package main

import (
	"strings"
	"testing"
)

func TestParseLineFormat(t *testing.T) {
	ans := "```\nITEMS\n" +
		"kind | name | name_en | quantity | unit | unit_price | total_price | applies_to | shared\n" +
		"product | Vöröshagyma KG | Onion | 2,294 | kg | 499 | 1 145 | - | 0\n" +
		"product | Szel. fehér kenyér | Sliced bread | 4 | db | 539 | 2156 | - | 0\n" +
		"product | Szel. fehér kenyér | Sliced bread | -4 | db | 539 | -2156 | - | 0\n" +
		"discount | Kedvezmény 30% | 30% discount | 1 | - | -648 | -648 | 1 | 0\n" +
		"product | Fish | Chips | Fish and chips | 1 | - | 2290 | 2290 | - | 1\n" + // stray "|" in name
		"META {\"merchant_name\": \"LIDL\", \"merchant_legal_name\": null, \"country\": \"HU\", \"currency\": \"HUF\", \"date\": null, \"time\": null, \"subtotal\": null, \"total\": 2787, \"payment_method\": \"card\", \"confidence\": 0.8, \"warnings\": [\"x\"]}\n" +
		"END\n```"
	r, err := parseReceipt(ans)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != 5 {
		t.Fatalf("want 5 items, got %d", len(r.Items))
	}
	if q := *r.Items[0].Quantity; q != 2.294 {
		t.Errorf("decimal comma: got %v", q)
	}
	if p := *r.Items[0].TotalPrice; p != 1145 {
		t.Errorf("thousands space: got %v", p)
	}
	if d := r.Items[3]; d.Kind != "discount" || d.AppliesToIndex == nil || *d.AppliesToIndex != 1 || d.Index != 3 {
		t.Errorf("discount row wrong: %+v", d)
	}
	if f := r.Items[4]; f.Name != "Fish | Chips" || !f.LikelyShared || *f.TotalPrice != 2290 {
		t.Errorf("stray pipe not merged into name: %+v", f)
	}
	if r.ComputedSum == nil || *r.ComputedSum != 2787 || *r.Total != 2787 || *r.MerchantName != "LIDL" || r.Date != nil {
		t.Errorf("meta/sum wrong: sum=%v total=%v", *r.ComputedSum, *r.Total)
	}
	if issues := validate(r); len(issues) != 0 {
		t.Errorf("should validate cleanly: %v", issues)
	}
}

func TestParseLineFormatErrors(t *testing.T) {
	cases := map[string]string{
		"not in the requested": `{"merchant_name": "x"}`,
		"META line is missing": "ITEMS\nproduct | A | - | 1 | - | 1 | 1 | - | 0\n",
		"could not be parsed": "ITEMS\nproduct | A | 1 | 1\n" +
			`META {"total": 1}` + "\nEND",
		"unknown kind": "ITEMS\nsnack | A | - | 1 | - | 1 | 1 | - | 0\n" + `META {"total": 1}`,
		"not a number": "ITEMS\nproduct | A | - | one | - | 1 | 1 | - | 0\n" + `META {"total": 1}`,
	}
	for want, ans := range cases {
		if _, err := parseReceipt(ans); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
	// Not a receipt: no item lines, null total. Valid, no issues.
	r, err := parseReceipt("ITEMS\nMETA {\"total\": null, \"confidence\": 0, \"warnings\": [\"not a receipt\"]}\nEND")
	if err != nil || len(r.Items) != 0 || len(validate(r)) != 0 {
		t.Fatalf("not-a-receipt answer: err=%v items=%d", err, len(r.Items))
	}
}
