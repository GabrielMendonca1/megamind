package main

import (
	"slices"
	"strings"
	"testing"
)

func TestReadKeys(t *testing.T) {
	keys, got := make(chan string), []string{}
	go readKeys(strings.NewReader("\x1b[A\x1b[Bq\r\x1b[5~\x1b[200~j\t"), keys)
	for k := range keys {
		got = append(got, k)
	}
	if want := []string{"up", "down", "q", "enter", "pageup", "j", "tab"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}
