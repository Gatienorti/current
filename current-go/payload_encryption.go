package current

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
)

// PayloadEncryptionOptions encrypts jobs on the selected stock connections.
// ActiveKey is used for writes. Keep previous keys until their jobs are gone.
type PayloadEncryptionOptions struct {
	Connections    []string
	ActiveKey      string
	Keys           map[string][]byte
	AllowPlaintext bool // Temporary rollout option for jobs already queued.
}

const maxJobPlaintext = 1 << 20
const maxJobCiphertext = 1380 * 1024
const terminalReceipts = "current_encrypted_job_terminal"

var encryptionKeyID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var errJobCiphertext = errors.New("current: encrypted queue payload could not be authenticated")
var errLostReservation = errors.New("current: encrypted job reservation changed before terminal settlement")

type payloadEncryption struct {
	connections    []string
	active         string
	keys           map[string]cipher.AEAD
	allowPlaintext bool
}

func newPayloadEncryption(o *PayloadEncryptionOptions) (*payloadEncryption, error) {
	if o == nil {
		return nil, nil
	}
	if len(o.Connections) == 0 || len(o.Keys) == 0 || len(o.Keys) > 16 {
		return nil, errors.New("current: encryption needs connections, an active key and at most 16 keys")
	}
	enc := &payloadEncryption{connections: slices.Clone(o.Connections), active: o.ActiveKey,
		keys: make(map[string]cipher.AEAD, len(o.Keys)), allowPlaintext: o.AllowPlaintext}
	for id, key := range o.Keys {
		if !encryptionKeyID.MatchString(id) || len(key) != 32 {
			return nil, errors.New("current: payload encryption requires named 32-byte keys")
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		enc.keys[id] = aead
	}
	if enc.keys[o.ActiveKey] == nil {
		return nil, errors.New("current: active queue encryption key is missing")
	}
	return enc, nil
}

func (d *Dashboard) queueEncryption(connection string) *payloadEncryption {
	if d.encryption != nil && slices.Contains(d.encryption.connections, connection) {
		return d.encryption
	}
	return nil
}

type sealedHeader struct {
	Version      int             `json:"version"`
	ID           string          `json:"id"`
	Job          string          `json:"job"`
	DispatchedAt int64           `json:"dispatched_at"`
	Data         json.RawMessage `json:"data"`
	Context      json.RawMessage `json:"context,omitempty"`
}

type sealedData struct {
	Current *sealedBody `json:"_current_encrypted"`
}

type sealedBody struct {
	Version    int    `json:"v"`
	Key        string `json:"key"`
	Ciphertext []byte `json:"ciphertext"`
}

func readSealedHeader(payload []byte) (sealedHeader, *sealedBody, error) {
	var h sealedHeader
	if len(payload) > maxJobCiphertext || json.Unmarshal(payload, &h) != nil ||
		h.Version != 1 || h.ID == "" || len(h.ID) > 100 || h.Job == "" || len(h.Job) > 1024 {
		return h, nil, errJobCiphertext
	}
	// Job data can be a scalar, array or object. The reserved key applies only
	// to objects, including when its value has been corrupted.
	data := bytes.TrimSpace(h.Data)
	if len(data) == 0 {
		return h, nil, errJobCiphertext
	}
	if data[0] != '{' {
		return h, nil, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return h, nil, errJobCiphertext
	}
	raw, exists := fields["_current_encrypted"]
	if !exists {
		return h, nil, nil
	}
	var body sealedBody
	if len(fields) != 1 || json.Unmarshal(raw, &body) != nil || body.Version != 1 || body.Key == "" {
		return h, nil, errJobCiphertext
	}
	return h, &body, nil
}

func sealedAAD(connection, queue string, h sealedHeader, key string) []byte {
	data, _ := json.Marshal([6]string{"current:queue:v1", connection, queue, h.ID, h.Job, key})
	return data
}

// A stock retry rewrites the outer dispatch time before calling Push.
// Decrypt the original, then reseal with that new time. A reservation instead
// checks that its stored timestamp matches the authenticated original.
func (e *payloadEncryption) unwrap(connection, queue string, h sealedHeader, body *sealedBody, retry bool) ([]byte, error) {
	aead := e.keys[body.Key]
	if aead == nil {
		return nil, errJobCiphertext
	}
	plain, err := aead.Open(nil, nil, body.Ciphertext, sealedAAD(connection, queue, h, body.Key))
	if err != nil || len(plain) > maxJobPlaintext {
		return nil, errJobCiphertext
	}
	var original sealedHeader
	if json.Unmarshal(plain, &original) != nil || original.Version != h.Version || original.ID != h.ID || original.Job != h.Job {
		return nil, errJobCiphertext
	}
	if original.DispatchedAt != h.DispatchedAt {
		if !retry {
			return nil, errJobCiphertext
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(plain, &fields); err != nil {
			return nil, errJobCiphertext
		}
		fields["dispatched_at"], _ = json.Marshal(h.DispatchedAt)
		return json.Marshal(fields)
	}
	return plain, nil
}

func (e *payloadEncryption) seal(connection, queue string, payload []byte) ([]byte, error) {
	h, body, err := readSealedHeader(payload)
	if err != nil {
		return nil, err
	}
	if body != nil {
		payload, err = e.unwrap(connection, queue, h, body, true)
		if err != nil {
			return nil, err
		}
	}
	if len(payload) > maxJobPlaintext {
		return nil, errors.New("current: queue payload exceeds the encryption size limit")
	}
	ciphertext := e.keys[e.active].Seal(nil, nil, payload, sealedAAD(connection, queue, h, e.active))
	h.Data, err = json.Marshal(sealedData{Current: &sealedBody{Version: 1, Key: e.active, Ciphertext: ciphertext}})
	if err != nil {
		return nil, err
	}
	// Stock v0.2 workers restore logged context before decoding job arguments.
	// An array fails that restore, quarantining ciphertext without invoking
	// the handler. Stock retry decodes and preserves this field without
	// restoring it. Our driver restores the authenticated original context.
	h.Context = json.RawMessage(`[]`)
	return json.Marshal(h)
}

func (e *payloadEncryption) open(connection, queue string, payload []byte) ([]byte, string, bool, error) {
	h, body, err := readSealedHeader(payload)
	if err != nil {
		return nil, "", false, err
	}
	if body == nil {
		if !e.allowPlaintext {
			return nil, "", false, errors.New("current: encrypted connection received a plaintext queue payload")
		}
		return payload, h.ID, true, nil
	}
	plain, err := e.unwrap(connection, queue, h, body, false)
	return plain, h.ID, false, err
}

type encryptedPushDriver struct {
	queue.Driver
	encryption *payloadEncryption
	connection string
}

func (d encryptedPushDriver) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	sealed, err := d.encryption.seal(d.connection, name, payload)
	if err != nil {
		return err
	}
	return d.Driver.Push(ctx, name, sealed, delay)
}

func (d *Dashboard) retryDriver(connection string, driver queue.Driver) queue.Driver {
	if e := d.queueEncryption(connection); e != nil {
		return encryptedPushDriver{Driver: driver, encryption: e, connection: connection}
	}
	return driver
}

// A stock worker reads plaintext from Payload. Intercept terminal failures so
// its SQL failed store keeps the original ciphertext, never that plaintext.
type encryptedReservation struct {
	queue.Reserved
	connection string
	id         string
	plain      []byte
	stored     []byte
	store      *db.DB
}

func (j *encryptedReservation) Payload() []byte { return j.plain }

func encryptedReceipt(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func configuredFailedWriter(ctx context.Context) *db.DB {
	if name := config.From(ctx).Queue.Failed.Connection; name != "" {
		ctx = db.Connection(ctx, name)
	}
	return db.From(ctx).Writer()
}

func prepareEncryptedReceipts(ctx context.Context) error {
	writer := db.From(ctx).Writer()
	ok, err := writer.Schema().HasTable(ctx, terminalReceipts)
	if err != nil || ok {
		return err
	}
	ddl := `CREATE TABLE IF NOT EXISTS current_encrypted_job_terminal (
		digest VARCHAR(64) NOT NULL PRIMARY KEY
	)`
	if writer.Dialect() == db.MySQL || writer.Dialect() == db.MariaDB {
		ddl += " ENGINE=InnoDB"
	}
	_, err = writer.Exec(ctx, ddl)
	return err
}

func receiptQuery(ctx context.Context, digest string) *db.Query {
	return db.Table(terminalReceipts).On(db.From(ctx).Writer()).Where("digest", "=", digest)
}

func (j *encryptedReservation) deleteTerminal(ctx context.Context, digest string) (bool, error) {
	held, err := j.Reserved.Delete(ctx)
	if err != nil || !held {
		return held, err
	}
	ctx = j.store.Context(ctx)
	_, err = receiptQuery(ctx, digest).Delete(ctx)
	return true, err
}

func (j *encryptedReservation) Fail(ctx context.Context, _ error) (bool, error) {
	cfg := config.From(ctx).Queue.Failed
	if cfg.Discard {
		return j.Reserved.Delete(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	held, err := j.Reserved.Renew(ctx)
	if err != nil || !held {
		return held, err
	}
	raw := j.Reserved.Payload()
	digest := encryptedReceipt(raw)
	err = db.Transaction(j.store.Context(ctx), func(txctx context.Context) error {
		n, err := receiptQuery(txctx, digest).InsertOrIgnore(txctx, db.Values{"digest": digest})
		if err != nil || n == 0 {
			return err
		}
		writer := db.From(txctx).Writer()
		// Use the stock insert shape. A fresh physical ID fences subsequent
		// retries against this exact failure generation.
		rows := db.Table(cfg.Table).On(writer)
		if _, err := rows.Where("job_id", "=", j.id).Delete(txctx); err != nil {
			return err
		}
		return rows.Insert(txctx, db.Values{
			"job_id": j.id, "connection": j.connection, "queue": j.Queue(),
			"payload": string(j.stored), "error": "Encrypted job failed; inspect Current for captured failure context.",
			"failed_at": time.Now(),
		})
	})
	if err != nil {
		return false, fmt.Errorf("current: keep encrypted job failure: %w", err)
	}
	held, err = j.deleteTerminal(ctx, digest)
	if err == nil && !held {
		return false, errLostReservation
	}
	return held, err
}
