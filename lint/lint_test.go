package main

import (
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestRules(t *testing.T) {
	for _, a := range []*analysis.Analyzer{storeErr, orderBy, bodyLimit, testClock, keepAlive, foreignVar, childOutput, lostReason} {
		t.Run(a.Name, func(t *testing.T) { analysistest.Run(t, analysistest.TestData(), a, a.Name) })
	}
}
