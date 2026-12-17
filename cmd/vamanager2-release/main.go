// Command vamanager2-release makes the signing key for node releases and signs them.
//
//	vamanager2-release keygen [--key PATH]
//	    Writes a new private key (mode 0600) and prints the public key, which goes in
//	    internal/nodeupdate/pubkey.go. Keep the private key off every server and out of git.
//
//	vamanager2-release sign --version 2.1.1 --file selfhosted=dist/X.exe [--file cloud=dist/Y.exe]
//	    [--key PATH] [--out dist/release-2.1.1.json]
//	    Writes the signed manifest (release.json) for the installers.
//
// The key defaults to $XDG_CONFIG_HOME/vamanager2/release-signing.key (~/.config/...).
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pterodactyl/wings/internal/nodeupdate"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = keygen(os.Args[2:])
	case "sign":
		err = sign(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vamanager2-release keygen [--key PATH]\n"+
		"       vamanager2-release sign --version V --file EDITION=PATH... [--key PATH] [--out PATH]")
	os.Exit(2)
}

func defaultKey() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "vamanager2", "release-signing.key")
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	path := fs.String("key", defaultKey(), "where to write the private key")
	_ = fs.Parse(args)
	if _, err := os.Stat(*path); err == nil {
		return fmt.Errorf("%s exists; nodes trust the key in it, so it is not replaced", *path)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(*path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(priv.Seed()) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "private key: %s (back it up; without it no node can be updated remotely)\n", *path)
	fmt.Println(base64.StdEncoding.EncodeToString(pub))
	return nil
}

type files map[string]string

func (f files) String() string { return fmt.Sprint(map[string]string(f)) }
func (f files) Set(v string) error {
	edition, path, ok := strings.Cut(v, "=")
	if !ok || (edition != "cloud" && edition != "selfhosted") || path == "" {
		return errors.New("use EDITION=PATH, with EDITION cloud or selfhosted")
	}
	f[edition] = path
	return nil
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyPath := fs.String("key", defaultKey(), "the private key")
	version := fs.String("version", "", "the release version, such as 2.1.1")
	platform := fs.String("platform", "windows-amd64", "the platform the installers are for")
	out := fs.String("out", "", "where to write release.json (default dist/release-VERSION.json)")
	in := files{}
	fs.Var(in, "file", "EDITION=PATH of an installer (repeatable)")
	_ = fs.Parse(args)
	*version = strings.TrimPrefix(*version, "v")
	if !nodeupdate.ValidVersion(*version) || len(in) == 0 {
		return errors.New("--version and at least one --file are needed")
	}
	if *out == "" {
		*out = filepath.Join("dist", "release-"+*version+".json")
	}

	b, err := os.ReadFile(*keyPath)
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("%s is not a release key", *keyPath)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if pub, _ := nodeupdate.Key(nodeupdate.PublicKey); pub != nil && !pub.Equal(priv.Public()) {
		return errors.New("this key is not the one in internal/nodeupdate/pubkey.go; nodes would refuse the release")
	}

	rel := nodeupdate.Release{
		Product:  nodeupdate.Product,
		Platform: *platform,
		Version:  *version,
		Created:  time.Now().UTC().Truncate(time.Second),
		Files:    map[string]nodeupdate.File{},
	}
	for edition, p := range in {
		sum, size, err := nodeupdate.HashFile(p)
		if err != nil {
			return err
		}
		rel.Files[edition] = nodeupdate.File{Name: filepath.Base(p), SHA256: sum, Size: size}
	}
	signed, err := nodeupdate.Sign(rel, priv)
	if err != nil {
		return err
	}
	j, err := json.MarshalIndent(signed, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(j, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "signed %s %s: %s\n", rel.Version, rel.Platform, *out)
	return nil
}
