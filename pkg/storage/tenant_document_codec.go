package storage

// The envelope of tenants.json. It is a fifth on-disk artefact, with its own
// version, independent of both snapshot formats:
//
//	{"version":1,"sha256":"<hash of content>","content":<content>}
//	{"version":2,"sealed":"<the version 1 document under the store's key>"}
//
// Storage does not know what the content means. It only promises that a read
// returns the content that a write got, or refuses.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/dd0wney/graphdb/pkg/encryption"
)

const (
	tenantDocumentVersion       = 1
	tenantDocumentSealedVersion = 2

	maxTenantDocumentContent = 16 << 20
	// The sealed form is about one third larger than its content, so the file
	// needs its own limit above the content limit.
	maxTenantDocumentFile = 24 << 20
)

type tenantDocumentEnvelope struct {
	Version int             `json:"version"`
	SHA256  string          `json:"sha256,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
	Sealed  []byte          `json:"sealed,omitempty"`
}

// encodeTenantDocument returns the bytes of tenants.json for content, sealed
// when engine is not nil.
func encodeTenantDocument(content []byte, engine encryption.EncryptDecrypter) ([]byte, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, content); err != nil {
		// The json error can quote the content, which holds the policies.
		return nil, errors.New("tenant document: the content is not valid JSON")
	}
	if compact.Len() > maxTenantDocumentContent {
		return nil, fmt.Errorf("%w: the content is %d bytes, above the %d-byte limit",
			ErrTenantDocumentTooLarge, compact.Len(), maxTenantDocumentContent)
	}

	// Built by hand: json.Marshal rewrites <, >, & and U+2028 inside a
	// RawMessage, and the hash would then not fit the stored content.
	sum := sha256.Sum256(compact.Bytes())
	plain := fmt.Appendf(nil, `{"version":%d,"sha256":"%x","content":`, tenantDocumentVersion, sum)
	plain = append(append(plain, compact.Bytes()...), '}')
	if engine == nil {
		return plain, nil
	}

	sealed, err := engine.Encrypt(plain)
	if err != nil {
		return nil, fmt.Errorf("tenant document: encrypt: %w", err)
	}
	data, err := json.Marshal(tenantDocumentEnvelope{Version: tenantDocumentSealedVersion, Sealed: sealed})
	if err != nil {
		return nil, fmt.Errorf("tenant document: marshal sealed document: %w", err)
	}
	return data, nil
}

// decodeTenantDocument returns the compact content of the bytes of
// tenants.json, and whether the file was sealed. No error holds bytes of the
// file.
func decodeTenantDocument(data []byte, engine encryption.EncryptDecrypter) (content []byte, sealed bool, err error) {
	if len(data) > maxTenantDocumentFile {
		return nil, false, fmt.Errorf("%w: the file is above the %d-byte limit",
			ErrTenantDocumentTooLarge, maxTenantDocumentFile)
	}
	env, err := parseTenantEnvelope(data)
	if err != nil {
		return nil, false, err
	}

	if env.Version == tenantDocumentSealedVersion {
		if env.SHA256 != "" || env.Content != nil || len(env.Sealed) == 0 {
			return nil, false, fmt.Errorf("%w: the sealed form has the wrong fields", ErrTenantDocumentDamaged)
		}
		if engine == nil {
			return nil, false, fmt.Errorf("%w: the tenant document is sealed", ErrEncryptionRequired)
		}
		plain, err := engine.Decrypt(env.Sealed)
		if err != nil {
			return nil, false, fmt.Errorf("%w: the sealed value did not decrypt, so the key is wrong or the file is damaged",
				ErrTenantDocumentDamaged)
		}
		if env, err = parseTenantEnvelope(plain); err != nil {
			return nil, false, err
		}
		sealed = true
	}

	if env.Version != tenantDocumentVersion {
		return nil, false, fmt.Errorf("%w: unsupported version %d", ErrTenantDocumentDamaged, env.Version)
	}
	if env.Sealed != nil || env.Content == nil {
		return nil, false, fmt.Errorf("%w: the plain form has the wrong fields", ErrTenantDocumentDamaged)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, env.Content); err != nil {
		return nil, false, fmt.Errorf("%w: the content is not valid JSON", ErrTenantDocumentDamaged)
	}
	if compact.Len() > maxTenantDocumentContent {
		return nil, false, fmt.Errorf("%w: the content is above the %d-byte limit",
			ErrTenantDocumentTooLarge, maxTenantDocumentContent)
	}
	sum := sha256.Sum256(compact.Bytes())
	if env.SHA256 != hex.EncodeToString(sum[:]) {
		return nil, false, fmt.Errorf("%w: the hash does not fit the content", ErrTenantDocumentDamaged)
	}
	return compact.Bytes(), sealed, nil
}

// parseTenantEnvelope accepts one JSON object with known fields and nothing
// after it. An older build that ignored a new field would drop it at its next
// write.
func parseTenantEnvelope(data []byte) (tenantDocumentEnvelope, error) {
	var env tenantDocumentEnvelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	// The json errors quote the input, so they are not wrapped.
	if err := dec.Decode(&env); err != nil {
		return env, fmt.Errorf("%w: not an envelope of known fields", ErrTenantDocumentDamaged)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return env, fmt.Errorf("%w: data follows the envelope", ErrTenantDocumentDamaged)
	}
	return env, nil
}
