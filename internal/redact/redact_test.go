package redact

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPathAndPatternRedaction(t *testing.T) {
	r, err := New([]byte("k"), Rules{Paths: []string{"params.arguments.password", "items.*.token"}}.WithDefaults())
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{
		"params": map[string]any{"arguments": map[string]any{"password": "hunter2", "user": "u-1"}},
		"items":  []any{map[string]any{"token": "t1"}, map[string]any{"token": "t2"}},
		"note":   "use sk-ABCDEFGHIJKLMNOPQRSTUV now",
	}
	out := r.Apply(in).(map[string]any)
	args := out["params"].(map[string]any)["arguments"].(map[string]any)
	if args["password"] == "hunter2" || args["user"] != "u-1" {
		t.Fatalf("path rule wrong: %v", args)
	}
	items := out["items"].([]any)
	if items[0].(map[string]any)["token"] == items[1].(map[string]any)["token"] {
		t.Fatal("different secrets got the same fingerprint")
	}
	if note := out["note"].(string); strings.Contains(note, "sk-") || !strings.HasPrefix(note, "use hmac:") {
		t.Fatalf("pattern rule wrong: %q", note)
	}
	if in["note"] != "use sk-ABCDEFGHIJKLMNOPQRSTUV now" {
		t.Fatal("Apply modified its input")
	}
}

func TestFingerprintsAreNotRedactedTwice(t *testing.T) {
	r, _ := New([]byte("k"), Rules{Paths: []string{"password"}})
	once := r.Apply(map[string]any{"password": "hunter2"}).(map[string]any)["password"]
	twice := r.Apply(map[string]any{"password": once}).(map[string]any)["password"]
	if once != twice {
		t.Fatalf("redacting a fingerprint changed it: %v -> %v", once, twice)
	}
}

func TestGitHubTokensAreRedactedInKeysToo(t *testing.T) {
	r, _ := New([]byte("k"), Rules{Paths: []string{"by_key.*.pin"}}.WithDefaults())
	fine, classic := "github_"+"pat_11FAKEFAKE0FakeFake_FakeFakeFake", "gh"+"p_FAKEFAKEFAKEFAKEFAKE0000"
	in := map[string]any{"text": "use " + fine, "by_key": map[string]any{classic: map[string]any{"pin": "1234", "name": "alice"}}}
	once := r.Apply(in)
	b, _ := json.Marshal(once)
	for _, secret := range []string{fine, classic, "1234"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("%s was not redacted: %s", secret, b)
		}
	}
	if !strings.Contains(string(b), "alice") {
		t.Errorf("a value without a secret changed: %s", b)
	}
	if twice, _ := json.Marshal(r.Apply(map[string]any{r.Fingerprint(classic): "x"})); !strings.Contains(string(twice), r.Fingerprint(classic)) {
		t.Errorf("a key that is already a fingerprint changed: %s", twice)
	}
}

func TestBodyRulesMatchWithAndWithoutThePrefix(t *testing.T) {
	for _, rule := range []string{"body.content.*.input.password", "content.*.input.password"} {
		r, _ := New([]byte("k"), Rules{Paths: []string{rule}})
		body := map[string]any{"content": []any{map[string]any{"input": map[string]any{"password": "hunter2", "user": "u-1"}}}}
		b, _ := json.Marshal(r.ApplyBody(body))
		if strings.Contains(string(b), "hunter2") || !strings.Contains(string(b), "u-1") {
			t.Errorf("%s: %s", rule, b)
		}
	}
}

func TestSealHidesOnlyTheUsersPatterns(t *testing.T) {
	key := []byte("k")
	rules := Rules{Patterns: []string{"hunter2", `emp-\d+`}, Paths: []string{"a.b"}}.WithDefaults()
	public, sealed, err := rules.Seal(key)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(public); sealed == "" || strings.Contains(string(b)+sealed, "hunter2") || strings.Contains(string(b), "emp-") {
		t.Fatalf("a user pattern is readable: %s %s", b, sealed)
	}
	back, err := public.Unseal(key, sealed)
	if err != nil || !reflect.DeepEqual(back, rules) {
		t.Errorf("got %v %v, want %v", back, err, rules)
	}
	if _, err := public.Unseal([]byte("other"), sealed); err == nil {
		t.Error("another key opened the patterns")
	}
	for _, bad := range []string{"zz", "00", sealed[:len(sealed)-2] + "00"} {
		if bad != sealed {
			if _, err := public.Unseal(key, bad); err == nil {
				t.Errorf("damaged value %q was accepted", bad)
			}
		}
	}
	if same, sealed, _ := (Rules{}.WithDefaults()).Seal(key); sealed != "" || !reflect.DeepEqual(same.Patterns, DefaultPatterns) {
		t.Errorf("default rules changed: %v %q", same, sealed)
	}
}
