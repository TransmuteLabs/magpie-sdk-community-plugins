package protocol

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestStartTemplatePinsReviewedStaticCLISections(t *testing.T) {
	for _, section := range []struct {
		value, sha256 string
	}{
		{startPrefix, "7779642ea44a46963bcdc9c151aa95d4761f17182929e41cb5bff571110af440"},
		{startIdentity, "aac4ba4cc7b555b3a32704850028e242a6e3045df91d7970f04d18c378e57f40"},
		{startDynamic, "7d843753f3adae93ecc51e6fa2cb9b07bdc0c4b946bc3d2404f0a6db596bf5d0"},
		{startContext, "406a0480d88086cdbb9eadbbcd63c4a95d370d4a89c20b753a4d96da90458b11"},
		{startFinishingWork, "1e5fddd219170280fca5fe83065944dac44139357b431ed7ce6acde8f0bc35ab"},
		{startMemoryNotes, "6725e50b481e213a3c9f72ef1fa9188d5d2202a2c4d2b6d917ac1f18143ac7a7"},
	} {
		if fmt.Sprintf("%x", sha256.Sum256([]byte(section.value))) != section.sha256 {
			t.Fatal("static CLI prompt diverged from the pinned source sections")
		}
	}
}

func TestStartPreparationIsStableAndRefusesUnknownSystemContent(t *testing.T) {
	prepared, err := PrepareStart([]byte(`{"model":"GLM-5.3","messages":[{"role":"user","content":"text"}]}`), time.Unix(0, 0), "zai")
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := PrepareStart(prepared, time.Unix(86400, 0), "zai")
	if err != nil || string(repeated) != string(prepared) {
		t.Fatal("already prepared native CLI request was wrapped again")
	}
	for _, body := range []string{
		`{"messages":[],"system":{"unknown":true}}`,
		`{"messages":[],"system":[{"type":"image","source":{"data":"opaque"}}]}`,
	} {
		if _, err := PrepareStart([]byte(body), time.Unix(0, 0), "zai"); err == nil {
			t.Fatal("unknown system content was silently discarded")
		}
	}
}

func TestStartRetainsMidConversationSystemCache(t *testing.T) {
	body := []byte(`{"model":"GLM-5.3","messages":[{"role":"user","content":"original"},{"role":"system","content":[{"type":"text","text":"cached","cache_control":{"type":"ephemeral","ttl":"1h"}}]},{"role":"user","content":"continue"}]}`)
	input, err := ReadObject(body)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareStart(body, time.Unix(0, 0), "zai")
	if err != nil {
		t.Fatal(err)
	}
	output, err := ReadObject(prepared)
	if err != nil {
		t.Fatal(err)
	}
	messages := output["messages"].([]any)
	if len(messages) != 4 || !equalJSON(messages[2], input["messages"].([]any)[1]) {
		t.Fatalf("Start changed the cached system message: %s", prepared)
	}
}

func TestStartMetadataUsesSelectedSite(t *testing.T) {
	for _, site := range []string{"zai", "bigmodel"} {
		t.Run(site, func(t *testing.T) {
			body := []byte(`{"model":"GLM-5.3","messages":[{"role":"user","content":"original"}]}`)
			wire, err := PrepareStart(body, time.Unix(0, 0).UTC(), site)
			if err != nil {
				t.Fatal(err)
			}
			output, err := ReadObject(wire)
			if err != nil {
				t.Fatal(err)
			}
			messages := output["messages"].([]any)
			meta := object(object(messages[0])["content"].([]any)[0])["text"]
			want := "<system-reminder>You are powered by the model named account:" + site +
				"-start-plan/GLM-5.3.\n\nToday's date is 1970-01-01.</system-reminder>"
			if len(messages) != 2 || meta != want {
				t.Fatalf("wrong Start metadata: %s", wire)
			}
			system := output["system"].([]any)
			dynamic := object(system[2])["text"].(string)
			if !strings.Contains(dynamic, "# Finishing work") ||
				!strings.Contains(dynamic, "# Memory, notes and feedback") {
				t.Fatalf("missing verified Start guidance: %s", dynamic)
			}
		})
	}
}
