package model_proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSearchExcerptPublicNetworkAndParsing(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.0.1", "169.254.169.254", "100.64.1.1", "::1", "::ffff:127.0.0.1", "fc00::1", "fe80::1", "192.0.2.1"} {
		if publicSearchAddress(netip.MustParseAddr(address)) {
			t.Errorf("nonpublic destination allowed: %s", address)
		}
	}
	for _, address := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !publicSearchAddress(netip.MustParseAddr(address)) {
			t.Errorf("public destination rejected: %s", address)
		}
	}
	for _, value := range []string{"http://example.org", "https://user:secret@example.org", "https://example.org:444/a", "file:///etc/passwd"} {
		if validSearchExcerptURL(value) {
			t.Errorf("URL allowed: %s", value)
		}
	}
	if !validSearchExcerptURL("https://example.org/path") {
		t.Fatal("public HTTPS URL rejected")
	}
	if _, err := fetchPublicSearchExcerpt(context.Background(), "https://127.0.0.1/"); err == nil {
		t.Fatal("loopback fetch succeeded")
	}
	for _, tc := range []struct{ html, want string }{
		{`<html><head><meta property="og:description" content="Actual source description with enough text."></head><body><p>Other text.</p></body></html>`, "Actual source description with enough text."},
		{`<style>fake text</style><script>fake()</script><p>Actual <b>source</b> &amp; data.</p>`, "Actual source & data."},
	} {
		if got := searchExcerptText([]byte(tc.html), "text/html"); got != tc.want {
			t.Fatalf("excerpt=%q want=%q", got, tc.want)
		}
	}
	if text := shortSearchExcerpt(strings.Repeat("中", 200)); !utf8.ValidString(text) || len([]rune(text)) != 150 {
		t.Fatal("excerpt truncated Unicode or exceeded 150 characters")
	}
}

func TestMappedCitationsValidateQuoteAndSeparateState(t *testing.T) {
	codec := newMappedToolCodec("r", "k")
	response := mappedFixtureResponse(mappedSearchFixture)
	if err := offloadResponseToMessagesWithTools(response, "gpt-6-luna", false, false, nil, codec); err != nil {
		t.Fatal(err)
	}
	var message map[string]any
	json.NewDecoder(response.Body).Decode(&message)
	original := map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": message["content"]}}}
	for _, tc := range []struct {
		name   string
		change func([]any)
		valid  bool
	}{
		{"unchanged", func([]any) {}, true},
		{"modified quote", func(b []any) {
			b[2].(map[string]any)["citations"].([]any)[0].(map[string]any)["cited_text"] = "invented"
		}, false},
		{"modified index", func(b []any) {
			b[2].(map[string]any)["citations"].([]any)[0].(map[string]any)["encrypted_index"] = "arbitrary"
		}, false},
		{"result token reused as index", func(b []any) {
			b[2].(map[string]any)["citations"].([]any)[0].(map[string]any)["encrypted_index"] = b[1].(map[string]any)["content"].([]any)[0].(map[string]any)["encrypted_content"]
		}, false},
		{"missing source result", func(b []any) { b[1].(map[string]any)["content"] = []any{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(original)
			var source map[string]any
			json.Unmarshal(raw, &source)
			blocks := source["messages"].([]any)[0].(map[string]any)["content"].([]any)
			tc.change(blocks)
			_, err := codec.restoreSearchHistory(source)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
}

func TestMappedSearchLoadsOnlyActualCitedPageExcerpts(t *testing.T) {
	body := strings.Replace(mappedSearchFixture, `,"snippet":"Actual source excerpt from the document."`, "", 1)
	codec := newMappedToolCodec("r", "k")
	calls := 0
	codec.sourceExcerpt = func(ctx context.Context, url string) (string, error) {
		calls++
		if url != "https://example.org/doc" {
			t.Fatalf("unexpected URL: %s", url)
		}
		return "Actual text fetched from the source page.", nil
	}
	if err := offloadResponseToMessagesWithTools(mappedFixtureResponse(body), "gpt-6-luna", true, false, nil, codec); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("page fetch calls=%d", calls)
	}
	codec = newMappedToolCodec("r", "k")
	codec.sourceExcerpt = func(context.Context, string) (string, error) { return "", errors.New("page unavailable") }
	var missing *mappedToolUnavailableError
	if err := offloadResponseToMessagesWithTools(mappedFixtureResponse(body), "gpt-6-luna", false, false, nil, codec); !errors.As(err, &missing) {
		t.Fatalf("unavailable source became an empty quotation: %v", err)
	}
}
