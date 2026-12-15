package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	channelProtocolLabel = "LR7-SC-v1"
	channelHandshakePath = "/api/v1/_secure/handshake"
	channelFinishPath    = "/api/v1/_secure/finish"
	channelMessagePath   = "/api/v1/_secure/message"
	channelMaxBody       = 2 << 20
	channelPendingTTL    = 2 * time.Minute
	channelSessionTTL    = 30 * time.Minute
)

type secureChannel struct {
	next              http.Handler
	signingKey        *ecdsa.PrivateKey
	allowCleartextAPI bool // Explicit temporary compatibility mode for previous-lab DAST tools.

	mu       sync.Mutex
	sessions map[string]*secureSession
}

type secureSession struct {
	mu sync.Mutex

	id                string
	transcriptHash    []byte
	clientFinishedKey []byte
	serverFinishedKey []byte
	clientAEAD        cipher.AEAD
	serverAEAD        cipher.AEAD
	clientIV          []byte
	serverIV          []byte
	clientSequence    uint64
	serverSequence    uint64
	clientFinished    []byte
	serverFinished    []byte
	established       bool
	expiresAt         atomic.Int64
}

type channelHandshakeRequest struct {
	ClientRandom    string `json:"client_random"`
	ClientPublicKey string `json:"client_public_key"`
}

type channelHandshakeResponse struct {
	SessionID       string `json:"session_id"`
	ServerRandom    string `json:"server_random"`
	ServerPublicKey string `json:"server_public_key"`
	Signature       string `json:"signature"`
}

type channelFinishRequest struct {
	SessionID string `json:"session_id"`
	Verify    string `json:"verify"`
}

type channelFinishResponse struct {
	Verify string `json:"verify"`
}

type channelEnvelope struct {
	SessionID  string `json:"session_id"`
	Sequence   string `json:"sequence"`
	Ciphertext string `json:"ciphertext"`
}

type channelApplicationRequest struct {
	Method  string            `json:"method"`
	Target  string            `json:"target"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type channelApplicationResponse struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"body"`
}

// loadChannelSigningKey loads a PKCS#8-encoded ECDSA P-256 private key from
// standard Base64. The private key is deliberately kept in the server's
// environment and is never returned by the handshake endpoint.
func loadChannelSigningKey(encoded string) (*ecdsa.PrivateKey, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(der) == 0 {
		return nil, errors.New("CHANNEL_SIGNING_PRIVATE_KEY_B64 must contain a Base64-encoded PKCS#8 ECDSA P-256 private key")
	}

	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("parse channel signing key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("channel signing key must be ECDSA P-256")
	}
	curve := elliptic.P256()
	if key.D == nil || key.D.Sign() <= 0 || key.D.Cmp(curve.Params().N) >= 0 ||
		key.X == nil || key.Y == nil || !curve.IsOnCurve(key.X, key.Y) {
		return nil, errors.New("channel signing key contains invalid P-256 parameters")
	}
	expectedX, expectedY := curve.ScalarBaseMult(key.D.Bytes())
	if expectedX.Cmp(key.X) != 0 || expectedY.Cmp(key.Y) != 0 {
		return nil, errors.New("channel signing key public and private parameters do not match")
	}
	return key, nil
}

func newSecureChannel(next http.Handler, signingKey *ecdsa.PrivateKey) *secureChannel {
	return &secureChannel{
		next:       next,
		signingKey: signingKey,
		sessions:   make(map[string]*secureSession),
	}
}

func (s *secureChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case channelHandshakePath:
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleHandshake(w, r)
		return
	case channelFinishPath:
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleFinish(w, r)
		return
	case channelMessagePath:
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleMessage(w, r)
		return
	default:
		// In the default mode, no REST endpoint is reachable as clear text. The
		// only public application endpoint is the health check outside /api/v1.
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			if s.allowCleartextAPI {
				s.next.ServeHTTP(w, r)
				return
			}
			writeJSON(w, http.StatusUpgradeRequired, map[string]string{"error": "secure channel required"})
			return
		}
		s.next.ServeHTTP(w, r)
	}
}

func (s *secureChannel) handleHandshake(w http.ResponseWriter, r *http.Request) {
	var request channelHandshakeRequest
	if err := decodeChannelJSON(w, r, &request, 8<<10); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid handshake"})
		return
	}

	clientRandom, err := base64.StdEncoding.DecodeString(request.ClientRandom)
	if err != nil || len(clientRandom) != 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid handshake"})
		return
	}
	clientPublicBytes, err := base64.StdEncoding.DecodeString(request.ClientPublicKey)
	if err != nil || len(clientPublicBytes) != 65 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid handshake"})
		return
	}
	clientPublicKey, err := ecdh.P256().NewPublicKey(clientPublicBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid handshake"})
		return
	}

	serverEphemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		log.Printf("secure channel ephemeral key generation failed: %v", err)
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	sharedSecret, err := serverEphemeral.ECDH(clientPublicKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid handshake"})
		return
	}

	serverRandom := make([]byte, 32)
	sessionIDBytes := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, serverRandom); err != nil {
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	if _, err := io.ReadFull(rand.Reader, sessionIDBytes); err != nil {
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	sessionID := hex.EncodeToString(sessionIDBytes)
	serverPublicBytes := serverEphemeral.PublicKey().Bytes()

	transcript := buildChannelTranscript(clientRandom, serverRandom, clientPublicBytes, serverPublicBytes, sessionIDBytes)
	transcriptHash := sha256.Sum256(transcript)
	digest := sha256.Sum256(transcript)
	signatureR, signatureS, err := ecdsa.Sign(rand.Reader, s.signingKey, digest[:])
	if err != nil {
		log.Printf("secure channel transcript signing failed: %v", err)
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	signature := encodeECDSASignature(signatureR, signatureS)

	salt := append(append(make([]byte, 0, 64), clientRandom...), serverRandom...)
	info := append([]byte(channelProtocolLabel+" key schedule\x00"), transcriptHash[:]...)
	keyMaterial := hkdfSHA256(sharedSecret, salt, info, 152)
	if len(keyMaterial) != 152 {
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	clientAEAD, err := newAES256GCM(keyMaterial[64:96])
	if err != nil {
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	serverAEAD, err := newAES256GCM(keyMaterial[108:140])
	if err != nil {
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}

	session := &secureSession{
		id:                sessionID,
		transcriptHash:    append([]byte(nil), transcriptHash[:]...),
		clientFinishedKey: append([]byte(nil), keyMaterial[0:32]...),
		serverFinishedKey: append([]byte(nil), keyMaterial[32:64]...),
		clientAEAD:        clientAEAD,
		serverAEAD:        serverAEAD,
		clientIV:          append([]byte(nil), keyMaterial[96:108]...),
		serverIV:          append([]byte(nil), keyMaterial[140:152]...),
	}

	session.expiresAt.Store(time.Now().Add(channelPendingTTL).UnixNano())
	s.mu.Lock()
	s.pruneExpiredLocked(time.Now())
	if len(s.sessions) >= 4096 {
		s.mu.Unlock()
		fail(w, http.StatusServiceUnavailable, "secure channel capacity reached")
		return
	}
	s.sessions[sessionID] = session
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, channelHandshakeResponse{
		SessionID:       sessionID,
		ServerRandom:    base64.StdEncoding.EncodeToString(serverRandom),
		ServerPublicKey: base64.StdEncoding.EncodeToString(serverPublicBytes),
		Signature:       base64.StdEncoding.EncodeToString(signature),
	})
}

func (s *secureChannel) handleFinish(w http.ResponseWriter, r *http.Request) {
	var request channelFinishRequest
	if err := decodeChannelJSON(w, r, &request, 8<<10); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid finished message"})
		return
	}
	provided, err := base64.StdEncoding.DecodeString(request.Verify)
	if err != nil || len(provided) != sha256.Size {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid finished message"})
		return
	}

	session := s.getSession(request.SessionID)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "secure session expired"})
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if !s.isCurrentSession(request.SessionID, session) || session.isExpired(time.Now()) {
		s.deleteSession(request.SessionID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "secure session expired"})
		return
	}

	if session.established {
		if !hmac.Equal(provided, session.clientFinished) {
			s.deleteSession(request.SessionID)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid finished message"})
			return
		}
		writeJSON(w, http.StatusOK, channelFinishResponse{Verify: base64.StdEncoding.EncodeToString(session.serverFinished)})
		return
	}

	expected := channelFinishedMAC(session.clientFinishedKey, "client finished", session.transcriptHash)
	if !hmac.Equal(provided, expected) {
		s.deleteSession(request.SessionID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid finished message"})
		return
	}

	session.clientFinished = append([]byte(nil), provided...)
	session.serverFinished = channelFinishedMAC(session.serverFinishedKey, "server finished", session.transcriptHash)
	session.established = true
	session.expiresAt.Store(time.Now().Add(channelSessionTTL).UnixNano())
	writeJSON(w, http.StatusOK, channelFinishResponse{Verify: base64.StdEncoding.EncodeToString(session.serverFinished)})
}

func (s *secureChannel) handleMessage(w http.ResponseWriter, r *http.Request) {
	var envelope channelEnvelope
	if err := decodeChannelJSON(w, r, &envelope, channelMaxBody); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid secure record"})
		return
	}
	sequence, err := strconv.ParseUint(envelope.Sequence, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid secure record"})
		return
	}
	ciphertext, err := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil || len(ciphertext) < 16 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid secure record"})
		return
	}

	session := s.getSession(envelope.SessionID)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "secure session expired"})
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if !s.isCurrentSession(envelope.SessionID, session) || !session.established || session.isExpired(time.Now()) {
		s.deleteSession(envelope.SessionID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "secure session expired"})
		return
	}
	if sequence != session.clientSequence {
		s.deleteSession(envelope.SessionID)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "secure record sequence rejected"})
		return
	}

	nonce := channelNonce(session.clientIV, sequence)
	aad := channelAAD(envelope.SessionID, "client-to-server", sequence)
	plaintext, err := session.clientAEAD.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		s.deleteSession(envelope.SessionID)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "secure record authentication failed"})
		return
	}
	session.clientSequence++

	var applicationRequest channelApplicationRequest
	if err := json.Unmarshal(plaintext, &applicationRequest); err != nil {
		s.writeEncryptedApplicationError(w, session, http.StatusBadRequest, "invalid application request")
		return
	}
	if err := validateChannelApplicationRequest(applicationRequest); err != nil {
		s.writeEncryptedApplicationError(w, session, http.StatusBadRequest, "invalid application request")
		return
	}

	body := strings.NewReader(applicationRequest.Body)
	innerRequest, err := http.NewRequestWithContext(r.Context(), applicationRequest.Method, applicationRequest.Target, body)
	if err != nil {
		s.writeEncryptedApplicationError(w, session, http.StatusBadRequest, "invalid application request")
		return
	}
	innerRequest.RequestURI = applicationRequest.Target
	innerRequest.RemoteAddr = r.RemoteAddr
	for name, value := range applicationRequest.Headers {
		innerRequest.Header.Set(name, value)
	}
	if innerRequest.Header.Get("X-Request-ID") == "" {
		innerRequest.Header.Set("X-Request-ID", r.Header.Get("X-Request-ID"))
	}

	recorder := newResponseRecorder()
	s.next.ServeHTTP(recorder, innerRequest)

	responsePayload := channelApplicationResponse{
		Status:  recorder.status,
		Headers: cloneResponseHeaders(recorder.header),
		Body:    append([]byte(nil), recorder.body.Bytes()...),
	}
	s.writeEncryptedResponse(w, session, responsePayload)
}

// A deliberately small recorder keeps the channel adapter independent from
// the HTTP business handlers. It records exactly the response they produced.
type channelResponseRecorder struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
}

func newResponseRecorder() *channelResponseRecorder {
	return &channelResponseRecorder{header: make(http.Header), status: http.StatusOK}
}

func (r *channelResponseRecorder) Header() http.Header { return r.header }

func (r *channelResponseRecorder) WriteHeader(statusCode int) {
	if r.wroteHeader || statusCode < 100 || statusCode > 999 {
		return
	}
	r.wroteHeader = true
	r.status = statusCode
}

func (r *channelResponseRecorder) Write(data []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.body.Write(data)
}

func cloneResponseHeaders(source http.Header) map[string][]string {
	result := make(map[string][]string)
	for name, values := range source {
		switch strings.ToLower(name) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade", "content-length", "date", "server":
			continue
		}
		result[name] = append([]string(nil), values...)
	}
	return result
}

func validateChannelApplicationRequest(request channelApplicationRequest) error {
	switch request.Method {
	case http.MethodGet, http.MethodPost, http.MethodPatch:
	default:
		return errors.New("unsupported method")
	}
	if len(request.Body) > maxRequestBody {
		return errors.New("request body too large")
	}
	parsed, err := url.ParseRequestURI(request.Target)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" || !strings.HasPrefix(parsed.Path, "/api/v1/") {
		return errors.New("invalid target")
	}
	if parsed.Path == channelHandshakePath || parsed.Path == channelFinishPath || parsed.Path == channelMessagePath {
		return errors.New("reserved target")
	}
	for name := range request.Headers {
		switch strings.ToLower(name) {
		case "accept", "authorization", "content-type", "idempotency-key", "x-request-id":
		default:
			return errors.New("unsupported request header")
		}
	}
	return nil
}

func (s *secureChannel) writeEncryptedApplicationError(w http.ResponseWriter, session *secureSession, status int, message string) {
	body, _ := json.Marshal(map[string]string{"error": message})
	s.writeEncryptedResponse(w, session, channelApplicationResponse{
		Status:  status,
		Headers: map[string][]string{"Content-Type": {"application/json; charset=utf-8"}},
		Body:    body,
	})
}

func (s *secureChannel) writeEncryptedResponse(w http.ResponseWriter, session *secureSession, response channelApplicationResponse) {
	plaintext, err := json.Marshal(response)
	if err != nil {
		log.Printf("secure channel response serialization failed: %v", err)
		fail(w, http.StatusInternalServerError, "secure channel unavailable")
		return
	}
	sequence := session.serverSequence
	nonce := channelNonce(session.serverIV, sequence)
	aad := channelAAD(session.id, "server-to-client", sequence)
	ciphertext := session.serverAEAD.Seal(nil, nonce, plaintext, aad)
	session.serverSequence++

	writeJSON(w, http.StatusOK, channelEnvelope{
		SessionID:  session.id,
		Sequence:   strconv.FormatUint(sequence, 10),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	})
}

func decodeChannelJSON(w http.ResponseWriter, r *http.Request, destination any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func (s *secureChannel) getSession(id string) *secureSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[id]
	if session == nil || session.isExpired(time.Now()) {
		delete(s.sessions, id)
		return nil
	}
	return session
}

func (s *secureChannel) deleteSession(id string) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *secureChannel) isCurrentSession(id string, expected *secureSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id] == expected
}

func (s *secureChannel) pruneExpiredLocked(now time.Time) {
	for id, session := range s.sessions {
		if session.isExpired(now) {
			delete(s.sessions, id)
		}
	}
}

func (session *secureSession) isExpired(now time.Time) bool {
	return now.UnixNano() > session.expiresAt.Load()
}

func buildChannelTranscript(clientRandom, serverRandom, clientPublic, serverPublic, sessionID []byte) []byte {
	transcript := make([]byte, 0, len(channelProtocolLabel)+1+32+32+65+65+32)
	transcript = append(transcript, []byte(channelProtocolLabel)...)
	transcript = append(transcript, 0)
	transcript = append(transcript, clientRandom...)
	transcript = append(transcript, serverRandom...)
	transcript = append(transcript, clientPublic...)
	transcript = append(transcript, serverPublic...)
	transcript = append(transcript, sessionID...)
	return transcript
}

func encodeECDSASignature(r, s *big.Int) []byte {
	const coordinateSize = 32
	result := make([]byte, coordinateSize*2)
	r.FillBytes(result[:coordinateSize])
	s.FillBytes(result[coordinateSize:])
	return result
}

func decodeECDSASignature(signature []byte) (*big.Int, *big.Int, error) {
	if len(signature) != 64 {
		return nil, nil, errors.New("invalid ECDSA P-256 signature size")
	}
	return new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]), nil
}

func newAES256GCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("AES-256 key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func channelFinishedMAC(key []byte, label string, transcriptHash []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(label))
	_, _ = mac.Write(transcriptHash)
	return mac.Sum(nil)
}

func channelNonce(baseIV []byte, sequence uint64) []byte {
	nonce := append([]byte(nil), baseIV...)
	var sequenceBytes [8]byte
	binary.BigEndian.PutUint64(sequenceBytes[:], sequence)
	for i := 0; i < len(sequenceBytes); i++ {
		nonce[len(nonce)-len(sequenceBytes)+i] ^= sequenceBytes[i]
	}
	return nonce
}

func channelAAD(sessionID, direction string, sequence uint64) []byte {
	sessionBytes, _ := hex.DecodeString(sessionID)
	aad := make([]byte, 0, len(channelProtocolLabel)+1+len(sessionBytes)+len(direction)+1+8)
	aad = append(aad, []byte(channelProtocolLabel)...)
	aad = append(aad, 0)
	aad = append(aad, sessionBytes...)
	aad = append(aad, []byte(direction)...)
	aad = append(aad, 0)
	var sequenceBytes [8]byte
	binary.BigEndian.PutUint64(sequenceBytes[:], sequence)
	aad = append(aad, sequenceBytes[:]...)
	return aad
}

// hkdfSHA256 implements RFC 5869 with SHA-256 using only the allowed
// cryptographic primitives. The channel derives a fixed 152-byte key block.
func hkdfSHA256(secret, salt, info []byte, length int) []byte {
	if length <= 0 || length > 255*sha256.Size {
		return nil
	}
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	extract := hmac.New(sha256.New, salt)
	_, _ = extract.Write(secret)
	prk := extract.Sum(nil)

	result := make([]byte, 0, length)
	var previous []byte
	for counter := byte(1); len(result) < length; counter++ {
		expand := hmac.New(sha256.New, prk)
		_, _ = expand.Write(previous)
		_, _ = expand.Write(info)
		_, _ = expand.Write([]byte{counter})
		previous = expand.Sum(nil)
		remaining := length - len(result)
		if remaining > len(previous) {
			remaining = len(previous)
		}
		result = append(result, previous[:remaining]...)
	}
	return result
}
