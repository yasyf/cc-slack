package main

import (
	"reflect"
	"regexp"
	"slices"
	"testing"
)

func TestAPRCardDrawsOnlySectionsHisWordsAskFor(t *testing.T) {
	asked := map[string]string{
		cardStaging:    "staging verification",
		cardStoredData: "migration and stored data",
		cardChanged:    "changes since previous card",
		cardSummary:    "technical summary",
		cardImpact:     "downstream impact",
		cardRefresher:  "codebase refresher",
		cardSurprise:   "unexpected changes",
		cardHateMost:   "key risks",
		cardPlan:       "plan deviations",
		"Show me":      "concrete evidence",
	}
	var pr cardPR
	fields := reflect.ValueOf(&pr).Elem()
	for i := range fields.NumField() {
		if f := fields.Field(i); f.Kind() == reflect.String {
			f.SetString("Words.")
		}
	}
	pr.URL, pr.Title = "https://github.com/acme/app/pull/1", ""
	drawn := map[string]bool{}
	for _, label := range regexp.MustCompile(`(?m)^\*([^*\n]+)\*[\n ]`).FindAllStringSubmatch(sectionText(slices.Concat(pr.section(view(), 0, 1, nil), pr.blocks(view(), true))), -1) {
		drawn[label[1]] = true
	}
	for label := range drawn {
		if asked[label] == "" {
			t.Errorf("a PR card draws a %q section, which no words of his ask for", label)
		}
	}
	for label, words := range asked {
		if !drawn[label] {
			t.Errorf("a PR card with every field filled draws no %q section, which he asked for in %s", label, words)
		}
	}
}
