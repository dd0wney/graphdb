package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/encryption"
)

func compactJSON(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(content)); err != nil {
		t.Fatalf("compact: %v", err)
	}
	return buf.Bytes()
}

// envelopeOf builds a version 1 envelope by hand, so that a test can change one
// thing and keep the hash correct.
func envelopeOf(version, hash, content, extra string) string {
	return `{"version":` + version + `,"sha256":"` + hash + `","content":` + content + extra + `}`
}

func TestTenantDocument_RoundTrip(t *testing.T) {
	contents := map[string]string{
		"object":            `{"tenants":[{"id":"acme"}],"masking_policies":{}}`,
		"spaces":            "{ \"a\" : [ 1 , 2 ] }\n",
		"html letters":      `{"name":"<a> & <b>"}`,
		"line separators":   "{\"name\":\"a\u2028b\u2029c\"}",
		"escaped surrogate": `{"name":"\ud800","other":"\u003c"}`,
		"invalid utf-8":     "{\"name\":\"a\xffb\"}",
		"null":              `null`,
	}
	for name, content := range contents {
		for _, engine := range []encryption.EncryptDecrypter{nil, testEncryptionEngine(t)} {
			data, err := encodeTenantDocument([]byte(content), engine)
			if err != nil {
				t.Fatalf("%s: encode: %v", name, err)
			}
			got, sealed, err := decodeTenantDocument(data, engine)
			if err != nil {
				t.Fatalf("%s: decode: %v", name, err)
			}
			if want := compactJSON(t, content); !bytes.Equal(got, want) {
				t.Errorf("%s: content = %q, want %q", name, got, want)
			}
			if sealed != (engine != nil) {
				t.Errorf("%s: sealed = %v with engine %v", name, sealed, engine != nil)
			}
			if engine != nil && bytes.Contains(data, []byte("name")) {
				t.Errorf("%s: a sealed file holds plain content", name)
			}
		}
	}
}

func TestTenantDocument_EncodeRefusesContentThatIsNotJSON(t *testing.T) {
	for _, content := range []string{``, `{`, `{} {}`} {
		if _, err := encodeTenantDocument([]byte(content), nil); err == nil {
			t.Errorf("encode accepted %q", content)
		}
	}
}

func TestTenantDocument_SealedWithoutKeyOrWithWrongKey(t *testing.T) {
	data, err := encodeTenantDocument([]byte(`{"a":1}`), testEncryptionEngine(t))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, _, err := decodeTenantDocument(data, nil); !errors.Is(err, ErrEncryptionRequired) {
		t.Errorf("no key: want ErrEncryptionRequired, got %v", err)
	}
	if _, _, err := decodeTenantDocument(data, wrongKeyEngine(t)); !errors.Is(err, ErrTenantDocumentDamaged) {
		t.Errorf("wrong key: want ErrTenantDocumentDamaged, got %v", err)
	}
}

func TestTenantDocument_RefusesDamage(t *testing.T) {
	content := `{"masking_policies":{"acme":{"properties":{"ssn":"full"}}}}`
	data, err := encodeTenantDocument([]byte(content), nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for i := range data {
		for bit := 0; bit < 8; bit++ {
			damaged := bytes.Clone(data)
			damaged[i] ^= 1 << bit
			got, _, err := decodeTenantDocument(damaged, nil)
			switch {
			case err != nil && !errors.Is(err, ErrTenantDocumentDamaged):
				t.Errorf("byte %d bit %d: want ErrTenantDocumentDamaged, got %v", i, bit, err)
			case err == nil && string(got) != content:
				t.Errorf("byte %d bit %d: accepted a different content %q", i, bit, got)
			}
		}
	}

	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	good := envelopeOf("1", hash, content, "")
	if _, _, err := decodeTenantDocument([]byte(good), nil); err != nil {
		t.Fatalf("control: a hand-made envelope was refused: %v", err)
	}
	engine := testEncryptionEngine(t)
	seal := func(inner string) string {
		sealed, err := engine.Encrypt([]byte(inner))
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		raw, err := json.Marshal(sealed)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return `{"version":2,"sealed":` + string(raw) + `}`
	}
	if _, _, err := decodeTenantDocument([]byte(seal(good)), engine); err != nil {
		t.Fatalf("control: a hand-made sealed envelope was refused: %v", err)
	}

	cases := map[string]string{
		"version 0":                     envelopeOf("0", hash, content, ""),
		"version 3":                     envelopeOf("3", hash, content, ""),
		"unknown field":                 envelopeOf("1", hash, content, `,"SECRET":1`),
		"unknown field in sealed":       strings.TrimSuffix(seal(good), "}") + `,"SECRET":1}`,
		"unknown field inside the seal": seal(envelopeOf("1", hash, content, `,"SECRET":1`)),
		"second version inside seal":    seal(envelopeOf("3", hash, content, "")),
		"seal inside a seal":            seal(seal(good)),
		"version 1 with sealed":         envelopeOf("1", hash, content, `,"sealed":"AAAA"`),
		"version 2 with content":        strings.TrimSuffix(seal(good), "}") + `,"content":{}}`,
		"second value":                  good + `{}`,
		"trailing letter":               good + `x`,
		"hash in upper case":            envelopeOf("1", strings.ToUpper(hash), content, ""),
		"no content":                    `{"version":1,"sha256":"` + hash + `"}`,
		"empty file":                    "",
		"only a secret":                 `SECRET`,
	}
	for name, in := range cases {
		_, _, err := decodeTenantDocument([]byte(in), engine)
		if !errors.Is(err, ErrTenantDocumentDamaged) {
			t.Errorf("%s: want ErrTenantDocumentDamaged, got %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: the error holds bytes of the file: %v", name, err)
		}
	}
}

func TestTenantDocument_Limits(t *testing.T) {
	atLimit := []byte(`"` + strings.Repeat("a", maxTenantDocumentContent-2) + `"`)
	over := []byte(`"` + strings.Repeat("a", maxTenantDocumentContent-1) + `"`)
	for _, engine := range []encryption.EncryptDecrypter{nil, testEncryptionEngine(t)} {
		data, err := encodeTenantDocument(atLimit, engine)
		if err != nil {
			t.Fatalf("at the limit: %v", err)
		}
		if len(data) >= maxTenantDocumentFile {
			t.Errorf("file of a content at the limit is %d bytes", len(data))
		}
		got, _, err := decodeTenantDocument(data, engine)
		if err != nil || len(got) != len(atLimit) {
			t.Errorf("decode at the limit: %d bytes, %v", len(got), err)
		}
		if _, err := encodeTenantDocument(over, engine); !errors.Is(err, ErrTenantDocumentTooLarge) {
			t.Errorf("over the limit: want ErrTenantDocumentTooLarge, got %v", err)
		}
	}

	// The reader has its own limit: a file can come from somewhere else.
	sum := sha256.Sum256(over)
	big := envelopeOf("1", hex.EncodeToString(sum[:]), string(over), "")
	if _, _, err := decodeTenantDocument([]byte(big), nil); !errors.Is(err, ErrTenantDocumentTooLarge) {
		t.Errorf("content over the limit on disk: want ErrTenantDocumentTooLarge, got %v", err)
	}
	huge := make([]byte, maxTenantDocumentFile+1)
	if _, _, err := decodeTenantDocument(huge, nil); !errors.Is(err, ErrTenantDocumentTooLarge) {
		t.Errorf("file over the limit: want ErrTenantDocumentTooLarge, got %v", err)
	}
}
