package main

import "testing"

func TestUnreached(t *testing.T) {
	source := `package a

// lint:testonly stands in for a server
func Fake() {}

// lint:testonly
func NoReason() {}

// lint:testonly far away

func Lost() {}
`
	raw := `[{"Path":"a","Funcs":[
		{"Name":"Fake","Position":{"File":"a.go","Line":4}},
		{"Name":"NoReason","Position":{"File":"a.go","Line":7}},
		{"Name":"Lost","Position":{"File":"a.go","Line":11}}]}]`
	found, err := unreached([]byte(raw), func(string) ([]byte, error) { return []byte(source), nil })
	if err != nil || len(found) != 2 {
		t.Fatalf("%v %v", found, err)
	}
	if found, err = unreached([]byte("[]"), nil); err != nil || len(found) != 0 {
		t.Fatalf("%v %v", found, err)
	}
	if _, err = unreached([]byte("no JSON"), nil); err == nil {
		t.Fatal("what deadcode did not say counts as clean")
	}
}
