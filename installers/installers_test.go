package installers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"  //nolint:gosec // test checksums
	"crypto/sha1" //nolint:gosec // test checksums
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dirFiles is Files on a plain directory, for tests.
type dirFiles string

func (d dirFiles) p(name string) string { return filepath.Join(string(d), filepath.FromSlash(name)) }

func (d dirFiles) Write(name string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(d.p(name)), 0o755); err != nil {
		return err
	}
	f, err := os.Create(d.p(name))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, r)
	return err
}

func (d dirFiles) Read(name string, limit int64) ([]byte, error) {
	b, err := os.ReadFile(d.p(name))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("too large")
	}
	return b, err
}

func (d dirFiles) Exists(name string) bool {
	_, err := os.Stat(d.p(name))
	return err == nil
}

func (d dirFiles) Remove(name string) error     { return os.Remove(d.p(name)) }
func (d dirFiles) Rename(from, to string) error { return os.Rename(d.p(from), d.p(to)) }

func hexOf(h interface{ Sum([]byte) []byte }) string { return hex.EncodeToString(h.Sum(nil)) }

func sha1Hex(b []byte) string   { h := sha1.New(); h.Write(b); return hexOf(h) }   //nolint:gosec
func sha256Hex(b []byte) string { h := sha256.New(); h.Write(b); return hexOf(h) } //nolint:gosec
func md5Hex(b []byte) string    { h := md5.New(); h.Write(b); return hexOf(h) }    //nolint:gosec

// upstream fakes every download source.
type upstream struct {
	*httptest.Server
	routes map[string][]byte
	hits   map[string]int
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{routes: map[string][]byte{}, hits: map[string]int{}}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		u.hits[key]++
		if r.Header.Get("User-Agent") == "" {
			http.Error(w, "no user agent", http.StatusForbidden)
			return
		}
		b, ok := u.routes[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) json(path string, v any) {
	b, _ := json.Marshal(v)
	u.routes[path] = b
}

func (u *upstream) urls() URLs {
	return URLs{
		MojangManifest: u.URL + "/mojang/manifest.json",
		PaperFill:      u.URL + "/fill",
		Purpur:         u.URL + "/purpur",
		FabricMeta:     u.URL + "/fabric",
		ForgePromos:    u.URL + "/forge/promotions_slim.json",
		ForgeMaven:     u.URL + "/forge-maven",
		NeoForgeMaven:  u.URL + "/neo-maven",
		BedrockLinks:   u.URL + "/bedrock/links",
		BedrockFiles:   u.URL + "/bedrock/files",
	}
}

// mojang serves the version manifest with one release.
func (u *upstream) mojang(release string, java int, server []byte) {
	ver, _ := json.Marshal(map[string]any{
		"javaVersion": map[string]any{"majorVersion": java},
		"downloads":   map[string]any{"server": map[string]any{"sha1": sha1Hex(server), "url": u.URL + "/mojang/server.jar"}},
	})
	u.routes["/mojang/"+release+".json"] = ver
	u.routes["/mojang/server.jar"] = server
	u.json("/mojang/manifest.json", map[string]any{
		"latest": map[string]any{"release": release, "snapshot": release},
		"versions": []any{map[string]any{
			"id": release, "url": u.URL + "/mojang/" + release + ".json", "sha1": sha1Hex(ver),
		}},
	})
}

func newContext(t *testing.T, u *upstream, vars map[string]string) (*Context, dirFiles, *[]string) {
	dir := dirFiles(t.TempDir())
	var logs []string
	return &Context{
		Files:   dir,
		Vars:    vars,
		Log:     func(s string) { logs = append(logs, s) },
		TempDir: t.TempDir(),
		URLs:    u.urls(),
	}, dir, &logs
}

func TestVanilla(t *testing.T) {
	u := newUpstream(t)
	u.mojang("26.4", 25, []byte("vanilla server"))
	c, dir, _ := newContext(t, u, map[string]string{"VANILLA_VERSION": "latest", "SERVER_JARFILE": "server.jar"})
	res, err := installVanilla(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Java != 25 {
		t.Fatalf("java %d", res.Java)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "vanilla server" {
		t.Fatalf("server.jar = %q", b)
	}
}

func TestDownloadRejectsDamagedFileAndKeepsOld(t *testing.T) {
	u := newUpstream(t)
	u.mojang("26.4", 25, []byte("vanilla server"))
	u.routes["/mojang/server.jar"] = []byte("tampered")
	c, dir, _ := newContext(t, u, map[string]string{})
	_ = dir.Write("server.jar", strings.NewReader("old"))
	if _, err := installVanilla(context.Background(), c); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("got %v", err)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "old" {
		t.Fatalf("server.jar = %q", b)
	}
	entries, _ := os.ReadDir(string(dir))
	if len(entries) != 1 {
		t.Fatalf("left behind %v", entries)
	}
}

func TestBadVariablesRefused(t *testing.T) {
	u := newUpstream(t)
	for _, vars := range []map[string]string{
		{"VANILLA_VERSION": "../../etc"},
		{"VANILLA_VERSION": "1.20?x=1"},
		{"SERVER_JARFILE": "../server.jar"},
		{"SERVER_JARFILE": `C:\Windows\x.jar`},
	} {
		c, _, _ := newContext(t, u, vars)
		if _, err := installVanilla(context.Background(), c); err == nil {
			t.Errorf("%v accepted", vars)
		}
	}
}

func TestPaperLatest(t *testing.T) {
	u := newUpstream(t)
	u.mojang("26.3", 25, []byte("x"))
	jar := []byte("paper jar")
	u.json("/fill/v3/projects/paper", map[string]any{"versions": map[string][]string{
		"26.4": {"26.4-rc-1"},
		"26.3": {"26.3", "26.3-rc-1"},
		"1.21": {"1.21.11", "1.21.4"},
	}})
	u.json("/fill/v3/projects/paper/versions/26.3/builds/latest", map[string]any{
		"id": 12, "downloads": map[string]any{"server:default": map[string]any{
			"url": u.URL + "/fill/paper.jar", "checksums": map[string]any{"sha256": sha256Hex(jar)},
		}},
	})
	u.routes["/fill/paper.jar"] = jar
	c, dir, _ := newContext(t, u, map[string]string{"MINECRAFT_VERSION": "latest", "BUILD_NUMBER": "latest", "DL_PATH": "http://169.254.169.254/"})
	res, err := installPaper(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "paper jar" || res.Java != 25 {
		t.Fatalf("server.jar = %q, java %d", b, res.Java)
	}
	for k := range u.hits {
		if strings.Contains(k, "169.254") {
			t.Fatal("DL_PATH was fetched")
		}
	}
}

func TestPurpur(t *testing.T) {
	u := newUpstream(t)
	u.mojang("1.21.4", 21, []byte("x"))
	jar := []byte("purpur jar")
	u.json("/purpur/v2/purpur", map[string]any{"metadata": map[string]any{"current": "1.21.4"}})
	u.json("/purpur/v2/purpur/1.21.4/latest", map[string]any{"build": "2416", "result": "SUCCESS", "md5": md5Hex(jar)})
	u.routes["/purpur/v2/purpur/1.21.4/2416/download"] = jar
	c, dir, _ := newContext(t, u, map[string]string{})
	res, err := installPurpur(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "purpur jar" || res.Java != 21 {
		t.Fatalf("server.jar = %q java %d", b, res.Java)
	}
}

func TestFabric(t *testing.T) {
	u := newUpstream(t)
	u.mojang("26.4", 25, []byte("x"))
	u.json("/fabric/v2/versions/game", []any{map[string]any{"version": "26.4.1-rc-1", "stable": false}, map[string]any{"version": "26.4", "stable": true}})
	u.json("/fabric/v2/versions/loader", []any{map[string]any{"version": "0.20.1", "stable": true}})
	u.json("/fabric/v2/versions/installer", []any{map[string]any{"version": "1.1.2", "stable": true}})
	u.routes["/fabric/v2/versions/loader/26.4/0.20.1/1.1.2/server/jar"] = []byte("fabric launcher")
	c, dir, _ := newContext(t, u, map[string]string{"MC_VERSION": "latest"})
	if _, err := installFabric(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "fabric launcher" {
		t.Fatalf("server.jar = %q", b)
	}
}

// fakeInstallerRun stands in for running an installer jar: it writes what
// the real installer leaves behind.
func fakeInstallerRun(t *testing.T, dir dirFiles, files map[string]string, gotJava *int) func(context.Context, RunSpec) error {
	return func(_ context.Context, spec RunSpec) error {
		if strings.Join(spec.Args, " ") != "-jar vam2-installer.jar --installServer" {
			t.Errorf("args = %q", spec.Args)
		}
		if !dir.Exists("vam2-installer.jar") {
			t.Error("installer not downloaded before running")
		}
		*gotJava = spec.Java
		for n, b := range files {
			if err := dir.Write(n, strings.NewReader(b)); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestForgeModern(t *testing.T) {
	u := newUpstream(t)
	u.mojang("1.20.1", 17, []byte("x"))
	inst := []byte("forge installer")
	u.json("/forge/promotions_slim.json", map[string]any{"promos": map[string]string{
		"1.20.1-latest": "47.4.9", "1.20.1-recommended": "47.4.0", "1.19.2-latest": "43.5.0",
	}})
	p := "/forge-maven/net/minecraftforge/forge/1.20.1-47.4.0/forge-1.20.1-47.4.0-installer.jar"
	u.routes[p] = inst
	u.routes[p+".sha1"] = []byte(sha1Hex(inst))
	c, dir, _ := newContext(t, u, map[string]string{"MC_VERSION": "latest", "BUILD_TYPE": "recommended"})
	var java int
	c.Run = fakeInstallerRun(t, dir, map[string]string{
		"libraries/net/minecraftforge/forge/1.20.1-47.4.0/unix_args.txt": "-p libraries/x.jar",
		"libraries/net/minecraftforge/forge/1.20.1-47.4.0/win_args.txt":  "-p libraries/x.jar;libraries/y.jar",
	}, &java)
	res, err := installForge(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if java != 17 || res.Java != 17 {
		t.Fatalf("java %d / %d", java, res.Java)
	}
	if b, _ := dir.Read("win_args.txt", 100); string(b) != "-p libraries/x.jar;libraries/y.jar" {
		t.Fatalf("win_args.txt = %q", b)
	}
	if !dir.Exists("unix_args.txt") || dir.Exists("vam2-installer.jar") {
		t.Fatal("args files not copied or installer left behind")
	}
}

func TestForgeLegacyRenamesJar(t *testing.T) {
	u := newUpstream(t)
	inst := []byte("old installer")
	u.json("/forge/promotions_slim.json", map[string]any{"promos": map[string]string{"1.12.2-recommended": "14.23.5.2860"}})
	p := "/forge-maven/net/minecraftforge/forge/1.12.2-14.23.5.2860/forge-1.12.2-14.23.5.2860-installer.jar"
	u.routes[p] = inst
	u.routes[p+".sha1"] = []byte(sha1Hex(inst) + "  forge-installer.jar\n")
	c, dir, _ := newContext(t, u, map[string]string{"MC_VERSION": "1.12.2"})
	var java int
	c.Run = fakeInstallerRun(t, dir, map[string]string{"forge-1.12.2-14.23.5.2860.jar": "forge server"}, &java)
	if _, err := installForge(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if java != 8 {
		t.Fatalf("java %d", java)
	}
	if b, _ := dir.Read("server.jar", 100); string(b) != "forge server" {
		t.Fatalf("server.jar = %q", b)
	}
}

func TestForgeInstallerChecksum(t *testing.T) {
	u := newUpstream(t)
	u.json("/forge/promotions_slim.json", map[string]any{"promos": map[string]string{"1.20.1-recommended": "47.4.0"}})
	p := "/forge-maven/net/minecraftforge/forge/1.20.1-47.4.0/forge-1.20.1-47.4.0-installer.jar"
	u.routes[p] = []byte("evil installer")
	u.routes[p+".sha1"] = []byte(strings.Repeat("a", 40))
	c, _, _ := newContext(t, u, map[string]string{"MC_VERSION": "1.20.1"})
	c.Run = func(context.Context, RunSpec) error {
		t.Fatal("ran an installer with a bad checksum")
		return nil
	}
	if _, err := installForge(context.Background(), c); err == nil {
		t.Fatal("no error")
	}
}

func TestNeoForge(t *testing.T) {
	u := newUpstream(t)
	u.mojang("1.21.1", 21, []byte("x"))
	inst := []byte("neo installer")
	u.routes["/neo-maven/net/neoforged/neoforge/maven-metadata.xml"] = []byte(`<metadata><versioning><versions>
<version>21.1.9</version><version>21.1.77</version><version>21.1.80-beta</version><version>21.4.10</version>
</versions></versioning></metadata>`)
	p := "/neo-maven/net/neoforged/neoforge/21.1.77/neoforge-21.1.77-installer.jar"
	u.routes[p] = inst
	u.routes[p+".sha1"] = []byte(sha1Hex(inst))
	c, dir, _ := newContext(t, u, map[string]string{"MC_VERSION": "1.21.1"})
	var java int
	c.Run = fakeInstallerRun(t, dir, map[string]string{"libraries/net/neoforged/neoforge/21.1.77/win_args.txt": "neo args"}, &java)
	if _, err := installNeoForge(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("win_args.txt", 100); string(b) != "neo args" || java != 21 {
		t.Fatalf("win_args.txt = %q java %d", b, java)
	}
}

func TestNeoForgeVersions(t *testing.T) {
	for mc, want := range map[string]string{"1.21.1": "21.1.", "1.21": "21.0.", "1.20.4": "20.4.", "26.4": "26.4.0.", "26.4.1": "26.4.1."} {
		if got := neoForgePrefix(mc); got != want {
			t.Errorf("prefix(%s) = %s, want %s", mc, got, want)
		}
	}
	for nv, want := range map[string]string{"21.1.77": "1.21.1", "21.0.5-beta": "1.21", "26.4.0.5-beta": "26.4", "26.4.1.3": "26.4.1"} {
		if got := minecraftForNeoForge(nv); got != want {
			t.Errorf("mc(%s) = %s, want %s", nv, got, want)
		}
	}
}

func bedrockZip(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, b := range files {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(b))
	}
	_ = zw.Close()
	return buf.Bytes()
}

func TestBedrockKeepsSettings(t *testing.T) {
	u := newUpstream(t)
	u.json("/bedrock/links", map[string]any{"result": map[string]any{"links": []any{
		map[string]any{"downloadType": "serverBedrockLinux", "downloadUrl": u.URL + "/bedrock/files/bin-linux/bedrock-server-1.26.70.3.zip"},
		map[string]any{"downloadType": "serverBedrockWindows", "downloadUrl": u.URL + "/bedrock/files/bin-win/bedrock-server-1.26.70.3.zip"},
	}}})
	u.routes["/bedrock/files/bin-win/bedrock-server-1.26.70.3.zip"] = bedrockZip(t, map[string]string{
		"bedrock_server.exe": "MZ bds", "server.properties": "server-port=19132", "behavior_packs/vanilla/manifest.json": "{}",
	})
	c, dir, _ := newContext(t, u, map[string]string{})
	c.Windows = true
	_ = dir.Write("server.properties", strings.NewReader("server-port=19200"))
	if _, err := installBedrock(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("bedrock_server.exe", 100); string(b) != "MZ bds" {
		t.Fatalf("bedrock_server.exe = %q", b)
	}
	if b, _ := dir.Read("server.properties", 100); string(b) != "server-port=19200" {
		t.Fatalf("settings replaced: %q", b)
	}
	if !dir.Exists("behavior_packs/vanilla/manifest.json") {
		t.Fatal("pack not unpacked")
	}
}

// A new Bedrock server lets anyone join; an update leaves server.properties alone (above).
func TestBedrockNewServerHasNoAllowlist(t *testing.T) {
	u := newUpstream(t)
	u.routes["/bedrock/files/bin-win/bedrock-server-1.26.70.3.zip"] = bedrockZip(t, map[string]string{
		"bedrock_server.exe": "MZ bds", "server.properties": "allow-list=true\r\n# If true then all connected players must be listed\r\nserver-port=19132\r\n",
	})
	c, dir, _ := newContext(t, u, map[string]string{"BEDROCK_VERSION": "1.26.70.3"})
	c.Windows = true
	if _, err := installBedrock(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	b, _ := dir.Read("server.properties", 1000)
	if want := "allow-list=false\r\n# If true then all connected players must be listed\r\nserver-port=19132\r\n"; string(b) != want {
		t.Fatalf("server.properties = %q, want %q", b, want)
	}
}

func TestBedrockRefusesUnsafePaths(t *testing.T) {
	u := newUpstream(t)
	u.routes["/bedrock/files/bin-win/bedrock-server-1.2.3.zip"] = bedrockZip(t, map[string]string{"../evil.exe": "x"})
	c, _, _ := newContext(t, u, map[string]string{"BEDROCK_VERSION": "1.2.3"})
	c.Windows = true
	if _, err := installBedrock(context.Background(), c); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("got %v", err)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.20.10", "1.20.9", 1}, {"26.1", "1.21.11", 1}, {"1.21", "1.21.1", -1}, {"21.1.80-beta", "21.1.80", -1}, {"47.4.0", "47.4.0", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestGuessJava(t *testing.T) {
	for mc, want := range map[string]int{"1.12.2": 8, "1.16.5": 8, "1.17.1": 16, "1.18.2": 17, "1.20.4": 17, "1.20.6": 21, "1.21.11": 21, "26.1": 25} {
		if got := guessJava(mc); got != want {
			t.Errorf("guessJava(%s) = %d, want %d", mc, got, want)
		}
	}
}

func TestDownloadResumesDroppedConnection(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789"), 100000)
	drops := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			_, _ = fmt.Sscanf(rg, "bytes=%d-", &start)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		}
		rest := payload[start:]
		if drops < 3 && len(rest) > 1000 {
			// Send part of it, then drop the connection.
			drops++
			_, _ = w.Write(rest[:len(rest)/3])
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		_, _ = w.Write(rest)
	}))
	defer srv.Close()
	dir := dirFiles(t.TempDir())
	c := &Context{Files: dir}
	if err := c.download(context.Background(), srv.URL+"/f", "f.bin", checksum{"sha256", sha256Hex(payload)}); err != nil {
		t.Fatal(err)
	}
	if b, _ := dir.Read("f.bin", 1<<21); !bytes.Equal(b, payload) || drops != 3 {
		t.Fatalf("got %d bytes after %d drops", len(b), drops)
	}
}
