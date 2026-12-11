// Package installers installs game servers on a native node, where there is
// no Docker to run an egg's install script in. Each installer does in Go what
// the egg's script does: it finds the version asked for, downloads the server
// from its official source, checks it against the published checksum and puts
// it in the server's files.
//
// Installers write only through Files, the node's sandboxed view of the
// server's files, so links a server created in its own files cannot send a
// write elsewhere. Programs an installer needs to run (the Forge installer)
// run through Context.Run, as the server's own restricted account.
package installers

import (
	"context"
	"crypto/md5"  //nolint:gosec // Purpur publishes only MD5 checksums
	"crypto/sha1" //nolint:gosec // Mojang and Maven publish SHA-1 checksums
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Files is the server's files, as the installer may change them. Names are
// slash-separated and relative to the server's directory.
type Files interface {
	Write(name string, r io.Reader) error
	Read(name string, limit int64) ([]byte, error)
	Exists(name string) bool
	Remove(name string) error
	Rename(from, to string) error
}

// RunSpec is a Java program an installer runs in the server's directory.
type RunSpec struct {
	Java int // the Java feature version to run it with
	Args []string
}

// Context is what an installer works with.
type Context struct {
	Files Files
	// Vars are the server's variables (MINECRAFT_VERSION, SERVER_JARFILE...).
	Vars map[string]string
	// Log shows a line in the install console.
	Log func(string)
	// Run runs a Java program in the server's directory and returns when it
	// exits; an exit code other than 0 is an error.
	Run func(ctx context.Context, spec RunSpec) error
	// TempDir is a node directory for downloads that cannot be streamed
	// straight into the server's files (archives to unpack).
	TempDir string
	// Windows selects the Windows build of servers that have one per
	// platform (Bedrock).
	Windows bool
	Client  *http.Client
	URLs    URLs
}

// Result is what an installer learned that the node needs to run the server.
type Result struct {
	// Java is the lowest Java feature version the installed server runs on,
	// or 0 if it does not run on Java or the version is unknown.
	Java int
}

// Installer installs or updates a server.
type Installer func(ctx context.Context, c *Context) (Result, error)

var registry = map[string]Installer{
	"none":     installNone,
	"vanilla":  installVanilla,
	"paper":    installPaper,
	"purpur":   installPurpur,
	"velocity": installVelocity,
	"fabric":   installFabric,
	"forge":    installForge,
	"neoforge": installNeoForge,
	"bedrock":  installBedrock,
}

// Get returns the installer with a name.
func Get(name string) (Installer, bool) {
	i, ok := registry[name]
	return i, ok
}

// Names lists the installers.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// URLs are the sources installers use. Tests point them at a fake server.
type URLs struct {
	MojangManifest string
	PaperFill      string
	Purpur         string
	FabricMeta     string
	ForgePromos    string
	ForgeMaven     string
	NeoForgeMaven  string
	BedrockLinks   string
	BedrockFiles   string
}

// DefaultURLs are the official sources.
var DefaultURLs = URLs{
	MojangManifest: "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
	PaperFill:      "https://fill.papermc.io",
	Purpur:         "https://api.purpurmc.org",
	FabricMeta:     "https://meta.fabricmc.net",
	ForgePromos:    "https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json",
	ForgeMaven:     "https://maven.minecraftforge.net",
	NeoForgeMaven:  "https://maven.neoforged.net/releases",
	BedrockLinks:   "https://net-secondary.web.minecraft-services.net/api/v1.0/download/links",
	BedrockFiles:   "https://www.minecraft.net/bedrockdedicatedserver",
}

func (c *Context) urls() URLs {
	u := c.URLs
	d := DefaultURLs
	for _, p := range []struct {
		v   *string
		def string
	}{
		{&u.MojangManifest, d.MojangManifest}, {&u.PaperFill, d.PaperFill}, {&u.Purpur, d.Purpur},
		{&u.FabricMeta, d.FabricMeta}, {&u.ForgePromos, d.ForgePromos}, {&u.ForgeMaven, d.ForgeMaven},
		{&u.NeoForgeMaven, d.NeoForgeMaven}, {&u.BedrockLinks, d.BedrockLinks}, {&u.BedrockFiles, d.BedrockFiles},
	} {
		if *p.v == "" {
			*p.v = p.def
		}
	}
	return u
}

func (c *Context) log(format string, args ...any) {
	if c.Log != nil {
		c.Log(fmt.Sprintf(format, args...))
	}
}

func (c *Context) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

// userAgent identifies the node to download sources; PaperMC requires one, and
// the minecraft.net CDN refuses some (with a URL in them).
const userAgent = "VAManager2-Node/2.0"

// maxDownload bounds a single download.
const maxDownload = 1 << 30

// safeValue matches the version strings installers put into URLs and paths.
var safeValue = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// jarName matches the file name a server variable may give the server jar.
var jarName = regexp.MustCompile(`^[\w.-]+\.jar$`)

// variable returns a server variable, or def if it is unset or "latest" is
// asked for with an empty value.
func (c *Context) variable(name, def string) string {
	v := strings.TrimSpace(c.Vars[name])
	if v == "" {
		return def
	}
	return v
}

// version returns a version variable, checked to be safe to use in a URL.
func (c *Context) version(name, def string) (string, error) {
	v := c.variable(name, def)
	if !safeValue.MatchString(v) || strings.Contains(v, "..") {
		return "", fmt.Errorf("%s is not a valid version: %q", name, v)
	}
	return v, nil
}

// jarFile returns the file name the server jar is saved as.
func (c *Context) jarFile(def string) (string, error) {
	v := c.variable("SERVER_JARFILE", def)
	if !jarName.MatchString(v) {
		return "", fmt.Errorf("SERVER_JARFILE must be a file name ending in .jar, not %q", v)
	}
	return v, nil
}

func (c *Context) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &httpError{url: url, status: resp.StatusCode}
	}
	return resp, nil
}

type httpError struct {
	url    string
	status int
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s answered %d %s", e.url, e.status, http.StatusText(e.status))
}

func isNotFound(err error) bool {
	var h *httpError
	return asHTTPError(err, &h) && h.status == http.StatusNotFound
}

func asHTTPError(err error, target **httpError) bool {
	h, ok := err.(*httpError)
	if ok {
		*target = h
	}
	return ok
}

// getJSON fetches a JSON document.
func (c *Context) getJSON(ctx context.Context, url string, v any) error {
	b, err := c.getBytes(ctx, url, 16<<20)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("reading %s: %w", url, err)
	}
	return nil
}

func (c *Context) getBytes(ctx context.Context, url string, limit int64) ([]byte, error) {
	resp, err := c.get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is too large", url)
	}
	return b, nil
}

// checksum is a published checksum of a download; an empty one is not
// checked (the source publishes none and is fetched over HTTPS).
type checksum struct {
	algo string // sha256, sha1 or md5
	hex  string
}

func (k checksum) hash() hash.Hash {
	switch k.algo {
	case "sha256":
		return sha256.New()
	case "sha1":
		return sha1.New() //nolint:gosec // checking a published checksum
	case "md5":
		return md5.New() //nolint:gosec // checking a published checksum
	}
	return nil
}

// download saves url as name in the server's files, checking the checksum.
// The file is written under a temporary name and only replaces name once it
// is complete and checked.
func (c *Context) download(ctx context.Context, url, name string, sum checksum) error {
	c.log("Downloading %s", path.Base(name))
	body, err := c.open(ctx, url)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", path.Base(name), err)
	}
	defer body.Close()

	tmp := path.Join(path.Dir(name), ".vam2-download-"+path.Base(name))
	var r io.Reader = io.LimitReader(body, maxDownload)
	h := sum.hash()
	if sum.hex != "" && h == nil {
		return fmt.Errorf("unknown checksum type %s", sum.algo)
	}
	if h != nil {
		r = io.TeeReader(r, h)
	}
	if err := c.Files.Write(tmp, r); err != nil {
		_ = c.Files.Remove(tmp)
		return fmt.Errorf("saving %s: %w", path.Base(name), err)
	}
	if h != nil && sum.hex != "" {
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, strings.TrimSpace(sum.hex)) {
			_ = c.Files.Remove(tmp)
			return fmt.Errorf("the download of %s is damaged: its %s checksum is %s, not %s", path.Base(name), sum.algo, got, sum.hex)
		}
	}
	if c.Files.Exists(name) {
		if err := c.Files.Remove(name); err != nil {
			_ = c.Files.Remove(tmp)
			return fmt.Errorf("replacing %s: %w", name, err)
		}
	}
	if err := c.Files.Rename(tmp, name); err != nil {
		_ = c.Files.Remove(tmp)
		return fmt.Errorf("saving %s: %w", name, err)
	}
	return nil
}

func installNone(context.Context, *Context) (Result, error) { return Result{}, nil }

// compareVersions compares dotted versions numerically ("1.20.10" > "1.20.9").
// Parts that are not numbers compare as text.
func compareVersions(a, b string) int {
	pa := strings.FieldsFunc(a, func(r rune) bool { return r == '.' || r == '-' || r == '+' })
	pb := strings.FieldsFunc(b, func(r rune) bool { return r == '.' || r == '-' || r == '+' })
	for i := 0; i < len(pa) || i < len(pb); i++ {
		// When one runs out, a further number makes the other newer ("1.21.1"
		// > "1.21") but a tag makes it older ("1.2-beta" < "1.2").
		if i >= len(pa) {
			if _, err := strconv.Atoi(pb[i]); err != nil {
				return 1
			}
			return -1
		}
		if i >= len(pb) {
			if _, err := strconv.Atoi(pa[i]); err != nil {
				return -1
			}
			return 1
		}
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		switch {
		case ea == nil && eb == nil:
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
		case ea == nil:
			return 1 // a release part beats a "rc" or "beta" part
		case eb == nil:
			return -1
		default:
			if c := strings.Compare(pa[i], pb[i]); c != 0 {
				return c
			}
		}
	}
	return 0
}

// releaseVersion matches release versions, without "-rc1", "-pre2" or
// "-SNAPSHOT".
var releaseVersion = regexp.MustCompile(`^\d+(\.\d+)*$`)
