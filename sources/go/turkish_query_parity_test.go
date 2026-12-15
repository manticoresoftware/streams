package main

import (
	"os"
	"testing"
)

// The staging report found a Turkish dotted-I difference. Check the actual
// Java PQ payload serialization followed by full Unicode lowercasing, not
// only standalone lowerBatch strings. The exact customer repro is separate.
func TestDottedIQueryPayloadParity(t *testing.T) {
	if os.Getenv("STREAMS_COMPAT_CLASSPATH") == "" {
		t.Skip("requires original Java PQ serialization oracle")
	}
	for _, mode := range []string{"0010", "0011"} {
		t.Run(mode, func(t *testing.T) {
			m := newMapper([]string{"title=>title", "whole_document=>json"}, map[string]string{"title": "text", "json": "json"}, mode)
			ref := javaReference("pq", m.configJSON)
			defer ref.close()
			for _, input := range []string{
				`{"title":"ÉCOLE МОСКВА Σ 😀","nested":{"İD":"A𐐀Z"}}`,
				`{"title":"İSTANBUL","nested":{"text":"İ I i ı"}}`,
				`{"title":"\u0130STANBUL","nested":{"text":"\u0130 I i \u0131"}}`,
				`{"title":"I\u0307STANBUL","nested":{"text":"I\u0307 I i ı"}}`,
			} {
				mapped, _, err := m.transform(input)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := compactJSON([]any{mapped})
				if err != nil {
					t.Fatal(err)
				}
				java, err := ref.call(input)
				if err != nil {
					t.Fatal(err)
				}
				goLower, err := lowerPQBatch(raw)
				if err != nil {
					t.Fatal(err)
				}
				javaLower, err := lowerBatch(java)
				if err != nil {
					t.Fatal(err)
				}
				assertSameJSON(t, goLower, javaLower)
				if os.Getenv("STREAMS_TEST_MBSTRING") == "1" {
					php, err := mbLower.call(java)
					if err != nil {
						t.Fatal(err)
					}
					assertSameJSON(t, goLower, php)
				}
			}
		})
	}
}

func TestPQUnicodeEscapesBeforeLowercase(t *testing.T) {
	const raw = `[{"İD":"İSTANBUL I\u0307 МОСКВА 😀","ASCII":"ABC"}]`
	const want = `[{"\u0130d":"\u0130stanbul i\u0307 \u041c\u041e\u0421\u041a\u0412\u0410 \ud83d\ude00","ascii":"abc"}]`
	if got, err := lowerPQBatch(raw); err != nil || got != want {
		t.Fatalf("PQ payload = %q, %v; want %q", got, err, want)
	}
}
