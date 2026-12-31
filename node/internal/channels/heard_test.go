package channels

import "testing"

func TestHeard(t *testing.T) {
	h := NewHeard()
	h.Add(Page{Items: []item{
		{Name: "Marlene da Conceição", person: true}, {Name: "Shop"}, {Name: "Li"}, {Name: "2026"}, {Name: "Ana"}, {Name: "Bakery Porto"},
		{From: "5511987650000@s.whatsapp.net", Date: "2026-12-29T10:05:00Z",
			Quote: "Hi! Two invoices of 1.005 show 2.01 on my bill, since 2026-12-29. Call +1 (415) 555-0199 or write to João.Lima@Example.test"},
		{From: `"Rui Prado" <rui@prado.test>`, Subject: "Your totals are wrong again, third time this month"},
		{From: "GitHub <a@github.test>"}, {From: "The Lumen Team <b@lumen.test>"}, {From: "Mrs Grace Oliveira"}, {From: "invoices@supplier.test"},
	}}, "lumen", "shop", "the-till")
	for text, want := range map[string]string{
		"Two invoices are a cent short because they are added before rounding.": "", // in its own words
		"shop: total() is wrong on 2026-12-29, 1.005 twice gives 2.01":          "",
		"Banana and analysis: a list of 20261 orders, line 555, Li 2026":        "", // whole words, short names, short numbers
		"commit 5511987a650000 of ref_55119876":                                 "a phone number or an email address",
		"Fix it for marlene   da conceicao.":                                    "the name of a chat or of somebody who wrote",
		"Marlene says the total on an invoice is wrong: fix the rounding.":      "a person's name",
		"Rui wrote again: the total is a cent short.":                           "a person's name",
		"Mrs. CONCEIÇÃO needs the invoice by Friday.":                           "a person's name",
		"Conceição waits":                                                 "a person's name",
		"Say \"Oliveira's bill\"":                                           "a person's name",
		"A grace period of 5 days; Ruins and Pradox":                        "", // no capital, or not the whole word
		"The bakery in Porto: Bakery and Porto":                             "", // of a group only the whole name
		"look at bakery porto":                                              "the name of a chat or of somebody who wrote",
		"The check at GitHub fails, Mrs X. Da capo. Lumen Shop, Till, Team": "", // not of a person
		"Invoices of the Supplier":                                          "", // of an address
		"ana's bill":                                                        "the name of a chat or of somebody who wrote",
		"rui prado wrote":                                                   "the name of a chat or of somebody who wrote",
		"call 98765-0000 now":                                               "a phone number or an email address",
		"555 0199":                                                          "a phone number or an email address",
		"mail joao.lima@example.TEST today":                                 "a phone number or an email address",
		"They say: TWO invoices, of 1.005 show 2.01":                        "a quote",
		"two invoices\nof 1.005\u200b show":                                 "",
		"totals are wrong again third time":                                 "a quote",
	} {
		if got := h.In(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
	h = NewHeard()
	h.Add(Page{Items: []item{{Quote: "请尽快修复发票总额"}}})
	if h.In("发票总额错误") != "" || h.In("他说请尽快修复发票") == "" {
		t.Error("a language without spaces")
	}
}
