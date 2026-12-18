// Command keygen creates the Hotsym license signing key and signs licenses with
// it. It works offline, and the private key never leaves the local machine.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coltonbawkins1-oss/hotsym/internal/license"
)

const usage = `keygen - offline Hotsym license signing

Usage:
  keygen init [--out ed25519_private.key]
  keygen sign --org ORG --tier starter|team|org --expires RFC3339
              [--key ed25519_private.key] [--repos owner/a,owner/b]

Omit --repos to license every repository of the organization.
`

const defaultKeyFile = "ed25519_private.key"

var tiers = []string{"starter", "team", "org"}

func main() {
	err := run(os.Args[1:])
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(os.Stderr, "keygen: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}
	switch args[0] {
	case "init":
		return runInit(args[1:])
	case "sign":
		return runSign(args[1:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q (to leave a flag empty, omit it)", fs.Name(), fs.Arg(0))
	}
	return nil
}

// --- init ---

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	out := fs.String("out", defaultKeyFile, "File to write the private key to; must not exist")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return fmt.Errorf("generate key: %w", err)
	}
	if err := writePrivateKey(*out, priv); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Private key written to %s. Back it up securely and never commit it.\n", *out)
	fmt.Fprintf(os.Stderr, "Replace PublicKey in internal/license/pubkey.go with:\n\n")
	printPublicKey(os.Stdout, pub)
	return nil
}

// writePrivateKey stores the key as hex. It refuses to replace an existing
// file, since losing a production key means no further licenses can be issued.
func writePrivateKey(name string, key ed25519.PrivateKey) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create private key file: %w", err)
	}
	_, err = fmt.Fprintln(f, hex.EncodeToString(key))
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(name)
		return fmt.Errorf("write private key file: %w", err)
	}
	return nil
}

func printPublicKey(w io.Writer, key ed25519.PublicKey) {
	fmt.Fprintln(w, "var PublicKey = ed25519.PublicKey{")
	for row := range slices.Chunk(key, 8) {
		cells := make([]string, len(row))
		for i, b := range row {
			cells[i] = fmt.Sprintf("0x%02x,", b)
		}
		fmt.Fprintf(w, "\t%s\n", strings.Join(cells, " "))
	}
	fmt.Fprintln(w, "}")
}

// --- sign ---

func runSign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	keyFile := fs.String("key", defaultKeyFile, "Private key file written by init")
	org := fs.String("org", "", "GitHub organization or user being licensed")
	tier := fs.String("tier", "", "License tier: "+strings.Join(tiers, ", "))
	repos := fs.String("repos", "", "Comma-separated owner/repo allowlist (default: every repository of the organization)")
	expires := fs.String("expires", "", "Expiry time in RFC3339, such as 2027-12-31T00:00:00Z")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	payload, err := buildPayload(*org, *tier, *repos, *expires)
	if err != nil {
		return err
	}
	key, err := readPrivateKey(*keyFile)
	if err != nil {
		return err
	}
	if !license.PublicKey.Equal(key.Public()) {
		fmt.Fprintln(os.Stderr, "keygen: warning: this key does not match PublicKey in internal/license/pubkey.go, so this build of Hotsym would reject the license")
	}
	token, err := signToken(key, payload)
	if err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}

// buildPayload validates the license fields, because a signed mistake cannot be
// revoked.
func buildPayload(org, tier, repos, expires string) (license.Payload, error) {
	var none license.Payload
	org = strings.TrimSpace(org)
	if org == "" || strings.Contains(org, "/") {
		return none, fmt.Errorf("--org must be an organization name, got %q", org)
	}
	if !slices.Contains(tiers, tier) {
		return none, fmt.Errorf("--tier must be one of %s, got %q", strings.Join(tiers, ", "), tier)
	}
	expiresAt, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return none, fmt.Errorf("--expires must be an RFC3339 time such as 2027-12-31T00:00:00Z, got %q", expires)
	}
	if !expiresAt.After(time.Now()) {
		return none, fmt.Errorf("--expires %s is in the past", expires)
	}

	allowlist := []string{} // encodes as [] rather than null
	if strings.TrimSpace(repos) != "" {
		for repo := range strings.SplitSeq(repos, ",") {
			repo = strings.TrimSpace(repo)
			owner, name, ok := strings.Cut(repo, "/")
			if !ok || name == "" || strings.Contains(name, "/") || !strings.EqualFold(owner, org) {
				return none, fmt.Errorf("--repos entry %q must have the form %s/repo", repo, org)
			}
			allowlist = append(allowlist, repo)
		}
	}
	return license.Payload{Org: org, Tier: tier, Repos: allowlist, ExpiresAt: expiresAt.UTC()}, nil
}

func readPrivateKey(name string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read private key: %w", err)
	}
	// Errors must not quote the file's contents.
	raw, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%s does not hold a %d-byte hex private key", name, ed25519.PrivateKeySize)
	}
	// The second half is the public key, which a damaged file may contradict.
	key := ed25519.PrivateKey(raw)
	if !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, fmt.Errorf("private key in %s is corrupt", name)
	}
	return key, nil
}

// signToken returns base64url(payloadJSON) + "." + base64url(signature), both
// unpadded. The signature covers the JSON bytes, not their encoding.
func signToken(key ed25519.PrivateKey, payload license.Payload) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode payload: %w", err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(data) + "." + enc.EncodeToString(ed25519.Sign(key, data)), nil
}
