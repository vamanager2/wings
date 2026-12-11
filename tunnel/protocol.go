// Package tunnel implements the outbound node tunnel used by VAManager 2.0.
//
// A node keeps one WebSocket open to the Panel's gateway (wss://<panel>/api/node/connect).
// The handshake is a signed challenge:
//
//	gateway -> node   {"type":"challenge","nonce":"<base64 32 bytes>"}
//	node    -> gateway {"type":"auth","node":"<uuid>","version":"..","os":"linux","signature":"<base64 ed25519 sig>"}
//	gateway -> node   {"type":"ok"}                      or {"type":"error","code":"revoked"|"unknown_node"|"bad_signature"}
//
// The signature covers SignedChallenge(nonce, uuid). After "ok" both sides switch the
// connection to binary frames and run yamux on it. The gateway opens streams; the node
// accepts them and serves its normal HTTP API on them, so the node's API handlers are
// unchanged and no inbound port is needed on the node.
package tunnel

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	// ProtocolVersion is part of every signed challenge so signatures cannot be replayed
	// against a different protocol.
	ProtocolVersion = "vamanager2-tunnel-v1"
	// ConnectPath is where nodes open the tunnel on the Panel.
	ConnectPath = "/api/node/connect"
	// PingInterval is the application-level keep-alive interval (yamux pings).
	PingInterval = 15 * time.Second
	// HandshakeTimeout bounds the challenge/response exchange.
	HandshakeTimeout = 15 * time.Second
	nonceSize        = 32
)

// Error codes the gateway sends when it refuses a node.
const (
	CodeRevoked      = "revoked"
	CodeUnknownNode  = "unknown_node"
	CodeBadSignature = "bad_signature"
	CodeBadRequest   = "bad_request"
	CodeUnavailable  = "unavailable"
)

var (
	// ErrRevoked means the Panel no longer accepts this node; it must be paired again.
	ErrRevoked = errors.New("tunnel: node has been revoked by the panel")
	// ErrUnknownNode means the Panel does not know this node (for example it was deleted).
	ErrUnknownNode = errors.New("tunnel: node is not known to the panel")
	// ErrBadSignature means the challenge signature did not verify.
	ErrBadSignature = errors.New("tunnel: challenge signature rejected")
)

type message struct {
	Type      string `json:"type"`
	Nonce     string `json:"nonce,omitempty"`
	Node      string `json:"node,omitempty"`
	Version   string `json:"version,omitempty"`
	OS        string `json:"os,omitempty"`
	Signature string `json:"signature,omitempty"`
	Code      string `json:"code,omitempty"`
}

// SignedChallenge is the exact byte string a node signs to answer a challenge.
func SignedChallenge(nonce []byte, nodeUUID string) []byte {
	return []byte(ProtocolVersion + "\n" + base64.StdEncoding.EncodeToString(nonce) + "\n" + nodeUUID)
}

// SignChallenge signs a challenge with the node's private key.
func SignChallenge(key ed25519.PrivateKey, nonce []byte, nodeUUID string) []byte {
	return ed25519.Sign(key, SignedChallenge(nonce, nodeUUID))
}

// VerifyChallenge checks a node's answer to a challenge.
func VerifyChallenge(pub ed25519.PublicKey, nonce []byte, nodeUUID string, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(nonce) != nonceSize {
		return false
	}
	return ed25519.Verify(pub, SignedChallenge(nonce, nodeUUID), sig)
}

func codeToError(code string) error {
	switch code {
	case CodeRevoked:
		return ErrRevoked
	case CodeUnknownNode:
		return ErrUnknownNode
	case CodeBadSignature:
		return ErrBadSignature
	default:
		return errors.New("tunnel: refused by gateway: " + code)
	}
}

func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = PingInterval
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.StreamOpenTimeout = 30 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}
