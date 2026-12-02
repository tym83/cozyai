package keymaterial

import (
	"os"
	"strings"
	"testing"
)

func TestGenerateParse(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		k, p, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(k, KeyPrefix+p+"_") {
			t.Fatalf("key %q does not start with prefix %q", k, p)
		}
		got, err := Parse(k)
		if err != nil || got != p {
			t.Fatalf("Parse(%q) = %q, %v", k, got, err)
		}
		if seen[k] {
			t.Fatal("duplicate key")
		}
		seen[k] = true
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"", "sk-other", "sk-cozy-abc_def", "sk-cozy-ABCDEFGH_" + strings.Repeat("a", 43),
		"sk-cozy-abcdefgh_" + strings.Repeat("a", 42), "sk-cozy-abcdefgh_" + strings.Repeat("-", 43),
		"sk-cozy-abcdefgh" + strings.Repeat("a", 44),
	} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) accepted", s)
		}
	}
}

func TestDisplayPrefix(t *testing.T) {
	k, p, _ := Generate()
	if DisplayPrefix(k, nil) != p {
		t.Fatal("gateway key prefix not used")
	}
	got := DisplayPrefix("external-material", []byte{0xab, 0xcd, 0xef, 0x12})
	if got != "xabcdef1" {
		t.Fatalf("DisplayPrefix = %q", got)
	}
}

func TestKeyring(t *testing.T) {
	old := []byte(strings.Repeat("o", 32))
	cur := []byte(strings.Repeat("c", 32))
	if _, err := NewKeyring("x", map[string][]byte{"a": cur}); err == nil {
		t.Fatal("missing current accepted")
	}
	if _, err := NewKeyring("a", map[string][]byte{"a": []byte("short")}); err == nil {
		t.Fatal("short secret accepted")
	}
	kr, err := NewKeyring("2", map[string][]byte{"1": old, "2": cur, "3": old})
	if err != nil {
		t.Fatal(err)
	}
	c := kr.Candidates("m")
	if len(c) != 3 || c[0].KeyID != "2" || c[1].KeyID != "3" || c[2].KeyID != "1" {
		t.Fatalf("order %+v", c)
	}
	if string(kr.Sum("1", "m")) == string(kr.Sum("2", "m")) {
		t.Fatal("different peppers gave the same hash")
	}
	dir := t.TempDir()
	write := func(n, v string) {
		if err := osWriteFile(dir+"/"+n, v); err != nil {
			t.Fatal(err)
		}
	}
	write("k1", string(old))
	write("k2", string(cur)+"\n")
	kr2, err := LoadKeyring(dir)
	if err != nil || kr2.Current() != "k2" {
		t.Fatalf("LoadKeyring: %v %v", kr2, err)
	}
	write("current", "k1")
	kr3, err := LoadKeyring(dir)
	if err != nil || kr3.Current() != "k1" {
		t.Fatalf("LoadKeyring current: %v", err)
	}
}

func osWriteFile(p, v string) error { return os.WriteFile(p, []byte(v), 0o600) }
