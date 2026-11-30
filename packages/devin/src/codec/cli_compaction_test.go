package devin

import (
	"bytes"
	"compress/gzip"
	"testing"
)

func TestCLICompactionUsesSelectedRoute(t *testing.T) {
	const selected = "group/fixture-models"
	for _, tc := range []struct {
		name, uid, legacy, want string
	}{
		{"helper UID", "compactor", "", selected},
		{"legacy helper", "", "compactor", selected},
		{"explicit UID takes precedence", "different/model", "compactor", "different/model"},
		{"unknown model is preserved", "other-helper", "", "other-helper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := fixturePrompt(1, "compactor prompt")
			request := fixtureFrame(0, join(fixtureText(14, tc.legacy), fixtureText(21, tc.uid), fixtureText(3, string(prompt))))
			body, err := RouteCLICompaction(request, selected)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := unframe(body)
			if err != nil {
				t.Fatal(err)
			}
			fields, err := projectedMessage(payload, map[int]int{3: 2, 14: textField, 21: textField})
			if err != nil {
				t.Fatal(err)
			}
			got := fields.text(21)
			if got == "" {
				got = fields.text(14)
			}
			if got != tc.want || !bytes.Equal(fields.data(3), prompt) {
				t.Fatalf("compaction model = %q, want %q, prompt changed = %v", got, tc.want, !bytes.Equal(fields.data(3), prompt))
			}
			if tc.want != selected && !bytes.Equal(body, request) {
				t.Fatal("ordinary model request was rewritten")
			}
		})
	}
}

func TestCLICompactionRecognizesCompressedFrame(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(fixtureText(21, "compactor")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	const selected = "group/fixture-models"
	got, err := RouteCLICompaction(fixtureFrame(1, compressed.Bytes()), selected)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, fixtureFrame(0, fixtureText(21, selected))) {
		t.Fatal("compressed compaction left its original model selector")
	}
}
