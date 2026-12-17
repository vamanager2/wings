// Package nodeupdate is how a Windows node updates itself from its Panel.
//
// A release is a signed manifest (release.json) plus the installers it names. The
// manifest is signed with an Ed25519 key that lives only on the machine that builds
// releases; the node and its service carry the public key (PublicKey) and install
// nothing whose signature does not check out. The Panel only stores and relays the
// files, so taking over a Panel is not enough to run code on the nodes paired with it.
//
// The flow:
//
//  1. The Panel sends the signed manifest to the node (POST /api/system/update).
//  2. The node checks it, downloads the installer for its edition from the Panel,
//     checks its size and SHA-256, warns the players on its servers, and leaves the
//     installer and the manifest in the update folder (Handoff).
//  3. The Windows service, which runs outside the node's job object, checks both again
//     and runs the installer silently. The installer stops the service, which stops
//     the game servers cleanly and remembers which were running; the new node starts
//     them again.
package nodeupdate

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Product is the product a node release manifest is for.
const Product = "vamanager2-node"

// Signed is release.json: the manifest's exact bytes and their signature, both base64.
type Signed struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// Release is a signed manifest.
type Release struct {
	Product  string          `json:"product"`
	Platform string          `json:"platform"` // windows-amd64
	Version  string          `json:"version"`
	Created  time.Time       `json:"created"`
	Files    map[string]File `json:"files"` // by edition: cloud, selfhosted
}

// File is one installer of a release.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"` // hex
	Size   int64  `json:"size"`
}

var (
	ErrNoKey     = errors.New("this build of the node has no release key, so it cannot update itself")
	ErrSignature = errors.New("the release is not signed with the VAManager release key")
)

var (
	fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.exe$`)
	hexHash  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	version  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)
)

// ValidVersion reports whether v is a version a release may have (2.1.0, 2.2.0-rc.1).
func ValidVersion(v string) bool { return version.MatchString(v) }

// Key decodes a base64 Ed25519 public key.
func Key(b64 string) (ed25519.PublicKey, error) {
	if b64 == "" {
		return nil, ErrNoKey
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("the node's release key is malformed")
	}
	return ed25519.PublicKey(b), nil
}

// Sign signs a release.
func Sign(r Release, key ed25519.PrivateKey) (Signed, error) {
	if err := r.check(); err != nil {
		return Signed{}, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return Signed{}, err
	}
	return Signed{
		Payload:   base64.StdEncoding.EncodeToString(b),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, b)),
	}, nil
}

// Verify checks the signature and returns the release it covers.
func Verify(s Signed, key ed25519.PublicKey) (*Release, error) {
	if len(key) != ed25519.PublicKeySize {
		return nil, ErrNoKey
	}
	payload, err := base64.StdEncoding.DecodeString(s.Payload)
	if err != nil {
		return nil, ErrSignature
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil || !ed25519.Verify(key, payload, sig) {
		return nil, ErrSignature
	}
	var r Release
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, fmt.Errorf("the release manifest is malformed: %w", err)
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r Release) check() error {
	if r.Product != Product {
		return fmt.Errorf("the release is for %q, not the node", r.Product)
	}
	if !ValidVersion(r.Version) {
		return fmt.Errorf("the release has an invalid version %q", r.Version)
	}
	if len(r.Files) == 0 {
		return errors.New("the release has no files")
	}
	for edition, f := range r.Files {
		if !fileName.MatchString(f.Name) || !hexHash.MatchString(f.SHA256) || f.Size <= 0 {
			return fmt.Errorf("the release's %s file is malformed", edition)
		}
	}
	return nil
}

// For returns the file to install on a node of this platform, edition and version,
// or why there is none.
func (r Release) For(platform, edition, current string) (File, error) {
	if r.Platform != platform {
		return File{}, fmt.Errorf("the release is for %s; this node is %s", r.Platform, platform)
	}
	if !Newer(r.Version, current) {
		return File{}, fmt.Errorf("the node already runs %s; the release is %s", current, r.Version)
	}
	f, ok := r.Files[edition]
	if !ok {
		return File{}, fmt.Errorf("the release has no installer for the %s edition", edition)
	}
	return f, nil
}

// Newer reports whether version a is newer than b. A build that is not a release
// ("develop") is older than every release; a pre-release is older than its release.
func Newer(a, b string) bool {
	av, aok := parse(a)
	bv, bok := parse(b)
	switch {
	case !aok:
		return false
	case !bok:
		return true
	}
	for i := range 3 {
		if av.n[i] != bv.n[i] {
			return av.n[i] > bv.n[i]
		}
	}
	switch {
	case av.pre == bv.pre:
		return false
	case av.pre == "":
		return true
	case bv.pre == "":
		return false
	}
	return av.pre > bv.pre
}

type parsed struct {
	n   [3]int
	pre string
}

func parse(v string) (parsed, bool) {
	v = strings.TrimPrefix(v, "v")
	if !ValidVersion(v) {
		return parsed{}, false
	}
	var p parsed
	core, pre, _ := strings.Cut(v, "-")
	p.pre = pre
	for i, s := range strings.SplitN(core, ".", 3) {
		n, err := strconv.Atoi(s)
		if err != nil {
			return parsed{}, false
		}
		p.n[i] = n
	}
	return p, true
}
