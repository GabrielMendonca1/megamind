package channels

import "testing"

func TestHeard(t *testing.T) {
	h := NewHeard()
	h.Add(Page{Items: []item{
		{Name: "Marlene Conceição"}, {Name: "Shop"}, {Name: "Li"}, {Name: "2026"}, {Name: "Ana"},
		{From: "5511987650000@s.whatsapp.net", Date: "2026-12-29T10:05:00Z",
			Quote: "Hi! Two invoices of 1.005 show 2.01 on my bill, since 2026-12-29. Call +1 (415) 555-0199 or write to João.Lima@Example.test"},
		{From: `"Rui Prado" <rui@prado.test>`, Subject: "Your totals are wrong again, third time this month"},
	}}, []string{"shop"})
	for text, want := range map[string]string{
		"Two invoices are a cent short because they are added before rounding.": "", // in its own words
		"shop: total() is wrong on 2026-12-29, 1.005 twice gives 2.01":          "",
		"Banana and analysis: a list of 20261 orders, line 555, Li 2026":        "", // whole words, short names, short numbers
		"commit 5511987a650000 of ref_55119876":                                 "a phone number or an email address",
		"Fix it for MARLENE   conceicao.":                                       "the name of a chat or of somebody who wrote",
		"Conceição e Marlene":                                                   "",
		"ana's bill":                                                            "the name of a chat or of somebody who wrote",
		"rui prado wrote":                                                       "the name of a chat or of somebody who wrote",
		"call 98765-0000 now":                                                   "a phone number or an email address",
		"555 0199":                                                              "a phone number or an email address",
		"mail joao.lima@example.TEST today":                                     "a phone number or an email address",
		"They say: TWO invoices, of 1.005 show 2.01":                            "a quote",
		"two invoices\nof 1.005\u200b show":                                     "",
		"totals are wrong again third time":                                     "a quote",
	} {
		if got := h.In(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
	h = NewHeard()
	h.Add(Page{Items: []item{{Quote: "请尽快修复发票总额"}}}, nil)
	if h.In("发票总额错误") != "" || h.In("他说请尽快修复发票") == "" {
		t.Error("a language without spaces")
	}
}
