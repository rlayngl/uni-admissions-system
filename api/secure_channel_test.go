package main

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type testChannelClient struct {
	sessionID  string
	clientAEAD interface {
		Seal(dst, nonce, plaintext, additionalData []byte) []byte
	}
	serverAEAD interface {
		Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
	}
	clientIV []byte
	serverIV []byte
}

func newTestChannelClient(t *testing.T, handler http.Handler, signingKey *ecdsa.PrivateKey) (*secureChannel, *testChannelClient) {
	t.Helper()
	server := newSecureChannel(handler, signingKey)
	clientRandom := make([]byte, 32)
	if _, err := rand.Read(clientRandom); err != nil {
		t.Fatalf("generate client random: %v", err)
	}
	clientEphemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ECDH key: %v", err)
	}
	clientPublicBytes := clientEphemeral.PublicKey().Bytes()

	handshakeBody, _ := json.Marshal(channelHandshakeRequest{
		ClientRandom:    base64.StdEncoding.EncodeToString(clientRandom),
		ClientPublicKey: base64.StdEncoding.EncodeToString(clientPublicBytes),
	})
	handshakeRecorder := httptest.NewRecorder()
	handshakeRequest := httptest.NewRequest(http.MethodPost, channelHandshakePath, strings.NewReader(string(handshakeBody)))
	server.ServeHTTP(handshakeRecorder, handshakeRequest)
	if handshakeRecorder.Code != http.StatusOK {
		t.Fatalf("handshake status = %d, body=%s", handshakeRecorder.Code, handshakeRecorder.Body.String())
	}
	var handshake channelHandshakeResponse
	if err := json.Unmarshal(handshakeRecorder.Body.Bytes(), &handshake); err != nil {
		t.Fatalf("decode handshake response: %v", err)
	}
	serverRandom, err := base64.StdEncoding.DecodeString(handshake.ServerRandom)
	if err != nil {
		t.Fatalf("decode server random: %v", err)
	}
	serverPublicBytes, err := base64.StdEncoding.DecodeString(handshake.ServerPublicKey)
	if err != nil {
		t.Fatalf("decode server public key: %v", err)
	}
	serverPublic, err := ecdh.P256().NewPublicKey(serverPublicBytes)
	if err != nil {
		t.Fatalf("parse server ECDH key: %v", err)
	}
	sessionIDBytes, err := hex.DecodeString(handshake.SessionID)
	if err != nil {
		t.Fatalf("decode session ID: %v", err)
	}
	signature, err := base64.StdEncoding.DecodeString(handshake.Signature)
	if err != nil {
		t.Fatalf("decode server signature: %v", err)
	}
	r, ss, err := decodeECDSASignature(signature)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	transcript := buildChannelTranscript(clientRandom, serverRandom, clientPublicBytes, serverPublicBytes, sessionIDBytes)
	digest := sha256.Sum256(transcript)
	if !ecdsa.Verify(&signingKey.PublicKey, digest[:], r, ss) {
		t.Fatal("server transcript signature did not verify")
	}

	sharedSecret, err := clientEphemeral.ECDH(serverPublic)
	if err != nil {
		t.Fatalf("derive ECDH secret: %v", err)
	}
	transcriptHash := sha256.Sum256(transcript)
	salt := append(append([]byte(nil), clientRandom...), serverRandom...)
	info := append([]byte(channelProtocolLabel+" key schedule\x00"), transcriptHash[:]...)
	material := hkdfSHA256(sharedSecret, salt, info, 152)
	clientAEAD, err := newAES256GCM(material[64:96])
	if err != nil {
		t.Fatalf("create client AEAD: %v", err)
	}
	serverAEAD, err := newAES256GCM(material[108:140])
	if err != nil {
		t.Fatalf("create server AEAD: %v", err)
	}

	clientFinished := channelFinishedMAC(material[:32], "client finished", transcriptHash[:])
	finishBody, _ := json.Marshal(channelFinishRequest{
		SessionID: handshake.SessionID,
		Verify:    base64.StdEncoding.EncodeToString(clientFinished),
	})
	finishRecorder := httptest.NewRecorder()
	finishRequest := httptest.NewRequest(http.MethodPost, channelFinishPath, strings.NewReader(string(finishBody)))
	server.ServeHTTP(finishRecorder, finishRequest)
	if finishRecorder.Code != http.StatusOK {
		t.Fatalf("finish status = %d, body=%s", finishRecorder.Code, finishRecorder.Body.String())
	}
	var finishResponse channelFinishResponse
	if err := json.Unmarshal(finishRecorder.Body.Bytes(), &finishResponse); err != nil {
		t.Fatalf("decode finish response: %v", err)
	}
	serverFinished, err := base64.StdEncoding.DecodeString(finishResponse.Verify)
	if err != nil {
		t.Fatalf("decode server Finished: %v", err)
	}
	wantServerFinished := channelFinishedMAC(material[32:64], "server finished", transcriptHash[:])
	if !hmacEqual(serverFinished, wantServerFinished) {
		t.Fatal("server Finished HMAC did not verify")
	}

	return server, &testChannelClient{
		sessionID:  handshake.SessionID,
		clientAEAD: clientAEAD,
		serverAEAD: serverAEAD,
		clientIV:   append([]byte(nil), material[96:108]...),
		serverIV:   append([]byte(nil), material[140:152]...),
	}
}

func hmacEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var difference byte
	for index := range a {
		difference |= a[index] ^ b[index]
	}
	return difference == 0
}

func (client *testChannelClient) makeEnvelope(t *testing.T, sequence uint64, payload channelApplicationRequest) channelEnvelope {
	t.Helper()
	plaintext, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal application request: %v", err)
	}
	ciphertext := client.clientAEAD.Seal(
		nil,
		channelNonce(client.clientIV, sequence),
		plaintext,
		channelAAD(client.sessionID, "client-to-server", sequence),
	)
	return channelEnvelope{
		SessionID:  client.sessionID,
		Sequence:   fmt.Sprint(sequence),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	}
}

func sendTestChannelEnvelope(t *testing.T, server *secureChannel, envelope channelEnvelope) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal secure envelope: %v", err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, channelMessagePath, strings.NewReader(string(body)))
	server.ServeHTTP(recorder, request)
	return recorder
}

func decodeTestChannelResponse(t *testing.T, client *testChannelClient, recorder *httptest.ResponseRecorder, sequence uint64) channelApplicationResponse {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("encrypted response status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	var envelope channelEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode encrypted response: %v", err)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		t.Fatalf("decode response ciphertext: %v", err)
	}
	plaintext, err := client.serverAEAD.Open(
		nil,
		channelNonce(client.serverIV, sequence),
		ciphertext,
		channelAAD(client.sessionID, "server-to-client", sequence),
	)
	if err != nil {
		t.Fatalf("decrypt server response: %v", err)
	}
	var response channelApplicationResponse
	if err := json.Unmarshal(plaintext, &response); err != nil {
		t.Fatalf("decode server response payload: %v", err)
	}
	return response
}

func newTestSigningKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	return key
}

func TestSecureChannelHandshakeFinishedAndEncryptedRequest(t *testing.T) {
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/test" {
			t.Errorf("unexpected inner request: %s %s", r.Method, r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret-token" {
			t.Errorf("Authorization header = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"result":"ok"}`))
	})
	server, client := newTestChannelClient(t, handler, newTestSigningKey(t))
	envelope := client.makeEnvelope(t, 0, channelApplicationRequest{
		Method:  "POST",
		Target:  "/api/v1/test?source=unit-test",
		Headers: map[string]string{"Authorization": "Bearer secret-token", "Content-Type": "application/json"},
		Body:    `{"comment":"plaintext must not be visible"}`,
	})
	recorder := sendTestChannelEnvelope(t, server, envelope)
	response := decodeTestChannelResponse(t, client, recorder, 0)
	if response.Status != http.StatusCreated {
		t.Fatalf("inner status = %d, want %d", response.Status, http.StatusCreated)
	}
	if string(response.Body) != `{"result":"ok"}` {
		t.Fatalf("inner body = %q", response.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("inner handler calls = %d, want 1", calls.Load())
	}
	if strings.Contains(recorder.Body.String(), "plaintext must not be visible") || strings.Contains(recorder.Body.String(), "secret-token") {
		t.Fatal("plaintext application data leaked into the outer HTTP response")
	}
}

func TestSecureChannelRejectsTamperingAndInvalidatesSession(t *testing.T) {
	var calls atomic.Int32
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	server, client := newTestChannelClient(t, handler, newTestSigningKey(t))
	envelope := client.makeEnvelope(t, 0, channelApplicationRequest{
		Method: "POST", Target: "/api/v1/test", Headers: map[string]string{"Content-Type": "application/json"},
		Body: `{"password":"do-not-leak"}`,
	})
	ciphertext, _ := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	ciphertext[len(ciphertext)-1] ^= 0x01
	envelope.Ciphertext = base64.StdEncoding.EncodeToString(ciphertext)

	recorder := sendTestChannelEnvelope(t, server, envelope)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("tampered record status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if calls.Load() != 0 {
		t.Fatal("business handler received a tampered record")
	}

	// A failed authentication closes the session; a corrected old packet does
	// not recover it or cause the application handler to run.
	replay := client.makeEnvelope(t, 0, channelApplicationRequest{
		Method: "POST", Target: "/api/v1/test", Headers: map[string]string{"Content-Type": "application/json"},
		Body: `{"password":"do-not-leak"}`,
	})
	replayRecorder := sendTestChannelEnvelope(t, server, replay)
	if replayRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("post-tamper packet status = %d, want %d", replayRecorder.Code, http.StatusUnauthorized)
	}
	if calls.Load() != 0 {
		t.Fatal("business handler received data after session invalidation")
	}
}

func TestSecureChannelRejectsOutOfOrderAndReplay(t *testing.T) {
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("ok"))
	})
	server, client := newTestChannelClient(t, handler, newTestSigningKey(t))
	request := channelApplicationRequest{Method: "GET", Target: "/api/v1/test", Headers: map[string]string{"Accept": "application/json"}}

	outOfOrder := sendTestChannelEnvelope(t, server, client.makeEnvelope(t, 1, request))
	if outOfOrder.Code != http.StatusConflict {
		t.Fatalf("out-of-order status = %d, want %d", outOfOrder.Code, http.StatusConflict)
	}
	if calls.Load() != 0 {
		t.Fatal("business handler received an out-of-order record")
	}

	server, client = newTestChannelClient(t, handler, newTestSigningKey(t))
	first := client.makeEnvelope(t, 0, request)
	firstResponse := sendTestChannelEnvelope(t, server, first)
	_ = decodeTestChannelResponse(t, client, firstResponse, 0)
	if calls.Load() != 1 {
		t.Fatalf("business handler calls = %d, want 1", calls.Load())
	}
	replayed := sendTestChannelEnvelope(t, server, first)
	if replayed.Code != http.StatusConflict {
		t.Fatalf("replay status = %d, want %d", replayed.Code, http.StatusConflict)
	}
	if calls.Load() != 1 {
		t.Fatal("replayed application request reached the business handler")
	}
}

func TestSecureChannelRejectsInvalidFinished(t *testing.T) {
	server := newSecureChannel(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("application handler must not run during handshake")
	}), newTestSigningKey(t))
	clientEphemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ECDH key: %v", err)
	}
	clientRandom := make([]byte, 32)
	if _, err := rand.Read(clientRandom); err != nil {
		t.Fatalf("generate client random: %v", err)
	}
	body, _ := json.Marshal(channelHandshakeRequest{
		ClientRandom:    base64.StdEncoding.EncodeToString(clientRandom),
		ClientPublicKey: base64.StdEncoding.EncodeToString(clientEphemeral.PublicKey().Bytes()),
	})
	handshakeRecorder := httptest.NewRecorder()
	server.ServeHTTP(handshakeRecorder, httptest.NewRequest(http.MethodPost, channelHandshakePath, strings.NewReader(string(body))))
	if handshakeRecorder.Code != http.StatusOK {
		t.Fatalf("handshake status = %d", handshakeRecorder.Code)
	}
	var handshake channelHandshakeResponse
	if err := json.Unmarshal(handshakeRecorder.Body.Bytes(), &handshake); err != nil {
		t.Fatalf("decode handshake response: %v", err)
	}
	wrongFinished := make([]byte, sha256.Size)
	if _, err := rand.Read(wrongFinished); err != nil {
		t.Fatalf("generate invalid Finished: %v", err)
	}
	finishBody, _ := json.Marshal(channelFinishRequest{
		SessionID: handshake.SessionID,
		Verify:    base64.StdEncoding.EncodeToString(wrongFinished),
	})
	finishRecorder := httptest.NewRecorder()
	server.ServeHTTP(finishRecorder, httptest.NewRequest(http.MethodPost, channelFinishPath, strings.NewReader(string(finishBody))))
	if finishRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("invalid Finished status = %d, want %d", finishRecorder.Code, http.StatusUnauthorized)
	}
	if server.getSession(handshake.SessionID) != nil {
		t.Fatal("session with invalid client Finished was not removed")
	}
}

func TestServerSignatureDoesNotVerifyWithDifferentPinnedKey(t *testing.T) {
	serverKey := newTestSigningKey(t)
	otherKey := newTestSigningKey(t)
	transcript := buildChannelTranscript(make([]byte, 32), make([]byte, 32), make([]byte, 65), make([]byte, 65), make([]byte, 32))
	digest := sha256.Sum256(transcript)
	signatureR, signatureS, err := ecdsa.Sign(rand.Reader, serverKey, digest[:])
	if err != nil {
		t.Fatalf("sign transcript: %v", err)
	}
	if !ecdsa.Verify(&serverKey.PublicKey, digest[:], signatureR, signatureS) {
		t.Fatal("signature did not verify with the matching server key")
	}
	if ecdsa.Verify(&otherKey.PublicKey, digest[:], signatureR, signatureS) {
		t.Fatal("signature unexpectedly verified with a different pinned key")
	}
}

func TestSecureChannelRejectsClearTextRESTRequests(t *testing.T) {
	var calls atomic.Int32
	server := newSecureChannel(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), newTestSigningKey(t))
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"password":"plain"}`))
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUpgradeRequired {
		t.Fatalf("clear-text API status = %d, want %d", recorder.Code, http.StatusUpgradeRequired)
	}
	if calls.Load() != 0 {
		t.Fatal("clear-text REST request reached the business handler")
	}
}

func TestSecureChannelClearTextCompatibilityMustBeExplicit(t *testing.T) {
	var calls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	server := newSecureChannel(next, newTestSigningKey(t))

	blocked := httptest.NewRecorder()
	server.ServeHTTP(blocked, httptest.NewRequest(http.MethodGet, "/api/v1/test", nil))
	if blocked.Code != http.StatusUpgradeRequired {
		t.Fatalf("default clear-text status = %d, want %d", blocked.Code, http.StatusUpgradeRequired)
	}

	server.allowCleartextAPI = true
	allowed := httptest.NewRecorder()
	server.ServeHTTP(allowed, httptest.NewRequest(http.MethodGet, "/api/v1/test", nil))
	if allowed.Code != http.StatusNoContent {
		t.Fatalf("explicit compatibility status = %d, want %d", allowed.Code, http.StatusNoContent)
	}
	if calls.Load() != 1 {
		t.Fatalf("inner handler calls = %d, want 1", calls.Load())
	}
}
