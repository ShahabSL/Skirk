package skirk

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	envelopeMagic = "SKB1"
	envelopeVer   = byte(1)
	sessionIDLen  = 16
	keyLen        = 32
	headerLen     = 39
	maxSequence   = uint64(1<<56 - 1)
	DirectionUp   = byte(1)
	DirectionDown = byte(2)
	FlagData      = byte(0)
	FlagFinal     = byte(1)
)

type Envelope struct {
	SessionID    [16]byte
	Direction    byte
	Sequence     uint64
	Flags        byte
	PlaintextLen uint32
	Ciphertext   []byte
}

func RandomSecret() (string, error) {
	key := make([]byte, keyLen)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return "base64:" + base64.StdEncoding.EncodeToString(key), nil
}

func NewSessionID() ([16]byte, error) {
	var sid [16]byte
	_, err := rand.Read(sid[:])
	return sid, err
}

func RandomClientID() (string, error) {
	return randomHexLabel("c", 16)
}

func RandomRunID() (string, error) {
	return randomHexLabel("r", 12)
}

func randomHexLabel(prefix string, n int) (string, error) {
	if n < 4 {
		n = 4
	}
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw), nil
}

func ParseSessionID(value string) ([16]byte, error) {
	if value == "" {
		return NewSessionID()
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return [16]byte{}, err
	}
	if len(raw) != sessionIDLen {
		return [16]byte{}, fmt.Errorf("session id must be %d bytes / 32 hex chars", sessionIDLen)
	}
	var sid [16]byte
	copy(sid[:], raw)
	return sid, nil
}

func SessionString(sid [16]byte) string {
	return hex.EncodeToString(sid[:])
}

func directionName(direction byte) string {
	switch direction {
	case DirectionUp:
		return "up"
	case DirectionDown:
		return "down"
	default:
		return fmt.Sprintf("dir%d", direction)
	}
}

func DeriveKey(secret string) ([]byte, error) {
	value := strings.TrimSpace(secret)
	switch {
	case strings.HasPrefix(value, "hex:"):
		raw, err := hex.DecodeString(value[4:])
		if err != nil {
			return nil, err
		}
		if len(raw) != keyLen {
			return nil, fmt.Errorf("hex key must be %d bytes", keyLen)
		}
		return raw, nil
	case strings.HasPrefix(value, "base64:"):
		raw, err := base64.StdEncoding.DecodeString(value[7:])
		if err != nil {
			return nil, err
		}
		if len(raw) != keyLen {
			return nil, fmt.Errorf("base64 key must be %d bytes", keyLen)
		}
		return raw, nil
	default:
		return hkdfSHA256([]byte(value), []byte("skirk-v1-static-salt"), []byte("skirk-blobq-aead-key"), keyLen), nil
	}
}

func DeriveMuxLaneKeyV4(secret string, sid [16]byte, direction byte, clientID, runID string, lane int) ([]byte, error) {
	base, err := DeriveKey(secret)
	if err != nil {
		return nil, err
	}
	if lane < 0 || lane > 255 {
		return nil, fmt.Errorf("mux lane out of range: %d", lane)
	}
	clientID = strings.TrimSpace(clientID)
	runID = strings.TrimSpace(runID)
	if clientID == "" || runID == "" {
		return nil, fmt.Errorf("client id and run id are required")
	}
	info := make([]byte, 0, len("skirk-mux-lane-aead-v4")+sessionIDLen+len(clientID)+len(runID)+4)
	info = append(info, []byte("skirk-mux-lane-aead-v4")...)
	info = append(info, sid[:]...)
	info = append(info, direction)
	info = append(info, []byte(clientID)...)
	info = append(info, 0)
	info = append(info, []byte(runID)...)
	info = append(info, 0, byte(lane))
	return hkdfSHA256(base, []byte("skirk-v4-mux-lane-salt"), info, keyLen), nil
}

// DeriveMuxLaneKeyV5 separates every sender process generation. A sequence
// counter may restart only after a fresh generation has changed the AEAD key.
func DeriveMuxLaneKeyV5(secret string, sid [16]byte, direction byte, clientID, runID string, lane int, generation string) ([]byte, error) {
	base, err := DeriveKey(secret)
	if err != nil {
		return nil, err
	}
	if lane < 0 || lane > 255 || (direction != DirectionUp && direction != DirectionDown) {
		return nil, errors.New("mux v5 lane or direction invalid")
	}
	if clientID != strings.TrimSpace(clientID) || runID != strings.TrimSpace(runID) ||
		!isSafeObjectSegment(clientID) || !isSafeObjectSegment(runID) {
		return nil, errors.New("mux v5 client or run id invalid")
	}
	gen, err := parseMuxGenerationV5(generation)
	if err != nil {
		return nil, err
	}
	info := make([]byte, 0, len("skirk-mux-lane-aead-v5")+sessionIDLen+len(clientID)+len(runID)+20)
	info = append(info, "skirk-mux-lane-aead-v5"...)
	info = append(info, sid[:]...)
	info = append(info, direction)
	info = append(info, clientID...)
	info = append(info, 0)
	info = append(info, runID...)
	info = append(info, 0, byte(lane))
	info = append(info, gen[:]...)
	return hkdfSHA256(base, []byte("skirk-v5-mux-lane-salt"), info, keyLen), nil
}

func parseMuxGenerationV5(generation string) ([16]byte, error) {
	var parsed [16]byte
	if len(generation) != 32 {
		return parsed, errors.New("mux v5 generation must be 128-bit lowercase hex")
	}
	raw, err := hex.DecodeString(generation)
	if err != nil || hex.EncodeToString(raw) != generation {
		return parsed, errors.New("mux v5 generation invalid")
	}
	copy(parsed[:], raw)
	if parsed == [16]byte{} {
		return parsed, errors.New("mux v5 generation must be nonzero")
	}
	return parsed, nil
}

func hkdfSHA256(ikm, salt, info []byte, length int) []byte {
	extract := hmac.New(sha256.New, salt)
	extract.Write(ikm)
	prk := extract.Sum(nil)

	var okm []byte
	var previous []byte
	counter := byte(1)
	for len(okm) < length {
		expand := hmac.New(sha256.New, prk)
		expand.Write(previous)
		expand.Write(info)
		expand.Write([]byte{counter})
		previous = expand.Sum(nil)
		okm = append(okm, previous...)
		counter++
	}
	return okm[:length]
}

// NewEnvelopeAEAD constructs a reusable AES-256-GCM AEAD for envelope sealing and opening.
func NewEnvelopeAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keyLen {
		return nil, fmt.Errorf("key must be %d bytes", keyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func Seal(key []byte, sid [16]byte, direction byte, sequence uint64, plaintext []byte, final bool) ([]byte, error) {
	gcm, err := NewEnvelopeAEAD(key)
	if err != nil {
		return nil, err
	}
	return SealWithAEAD(gcm, sid, direction, sequence, plaintext, final)
}

// SealWithAEAD encrypts plaintext into a single pre-sized envelope buffer using a caller-supplied AEAD.
func SealWithAEAD(gcm cipher.AEAD, sid [16]byte, direction byte, sequence uint64, plaintext []byte, final bool) ([]byte, error) {
	if gcm == nil {
		return nil, errors.New("envelope AEAD is nil")
	}
	if sequence > maxSequence {
		return nil, errors.New("sequence out of supported nonce range")
	}
	flags := FlagData
	if final {
		flags = FlagFinal
	}
	out := make([]byte, headerLen, headerLen+len(plaintext)+gcm.Overhead())
	copy(out[0:4], envelopeMagic)
	out[4] = envelopeVer
	copy(out[5:21], sid[:])
	out[21] = direction
	out[22] = flags
	binary.BigEndian.PutUint64(out[23:31], sequence)
	binary.BigEndian.PutUint32(out[31:35], uint32(len(plaintext)))
	binary.BigEndian.PutUint32(out[35:39], uint32(len(plaintext)+gcm.Overhead()))
	return gcm.Seal(out, nonce(sid, direction, sequence), plaintext, out[:headerLen]), nil
}

func parseEnvelopeHeader(data []byte) (Envelope, error) {
	if len(data) < headerLen {
		return Envelope{}, errors.New("envelope too short")
	}
	header := data[:headerLen]
	if !bytes.Equal(header[0:4], []byte(envelopeMagic)) {
		return Envelope{}, errors.New("bad envelope magic")
	}
	if header[4] != envelopeVer {
		return Envelope{}, fmt.Errorf("unsupported envelope version %d", header[4])
	}
	var sid [16]byte
	copy(sid[:], header[5:21])
	ciphertextLen := binary.BigEndian.Uint32(header[35:39])
	if int(ciphertextLen) != len(data)-headerLen {
		return Envelope{}, errors.New("ciphertext length mismatch")
	}
	return Envelope{
		SessionID:    sid,
		Direction:    header[21],
		Sequence:     binary.BigEndian.Uint64(header[23:31]),
		Flags:        header[22],
		PlaintextLen: binary.BigEndian.Uint32(header[31:35]),
		Ciphertext:   data[headerLen:],
	}, nil
}

func openEnvelopeWithAEAD(gcm cipher.AEAD, env Envelope, data []byte) (Envelope, []byte, error) {
	plaintext, err := gcm.Open(nil, nonce(env.SessionID, env.Direction, env.Sequence), env.Ciphertext, data[:headerLen])
	if err != nil {
		return Envelope{}, nil, err
	}
	if len(plaintext) != int(env.PlaintextLen) {
		return Envelope{}, nil, errors.New("plaintext length mismatch")
	}
	return env, plaintext, nil
}

func OpenEnvelope(key, data []byte) (Envelope, []byte, error) {
	env, err := parseEnvelopeHeader(data)
	if err != nil {
		return Envelope{}, nil, err
	}
	gcm, err := NewEnvelopeAEAD(key)
	if err != nil {
		return Envelope{}, nil, err
	}
	return openEnvelopeWithAEAD(gcm, env, data)
}

// OpenEnvelopeWithAEAD authenticates and decrypts an envelope using a caller-supplied AEAD.
func OpenEnvelopeWithAEAD(gcm cipher.AEAD, data []byte) (Envelope, []byte, error) {
	if gcm == nil {
		return Envelope{}, nil, errors.New("envelope AEAD is nil")
	}
	env, err := parseEnvelopeHeader(data)
	if err != nil {
		return Envelope{}, nil, err
	}
	return openEnvelopeWithAEAD(gcm, env, data)
}

func nonce(sid [16]byte, direction byte, sequence uint64) []byte {
	out := make([]byte, 12)
	copy(out[0:4], sid[:4])
	out[4] = direction
	for i := 0; i < 7; i++ {
		out[11-i] = byte(sequence >> (8 * i))
	}
	return out
}
