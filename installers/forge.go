package installers

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// sha1Of fetches a Maven ".sha1" file.
func (c *Context) sha1Of(ctx context.Context, url string) (string, error) {
	b, err := c.getBytes(ctx, url+".sha1", 1024)
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 || len(f[0]) != 40 {
		return "", fmt.Errorf("%s.sha1 is not a SHA-1 checksum", url)
	}
	return f[0], nil
}

// copyFile copies a small file within the server's files.
func (c *Context) copyFile(from, to string) error {
	b, err := c.Files.Read(from, 4<<20)
	if err != nil {
		return err
	}
	return c.Files.Write(to, bytes.NewReader(b))
}

// runInstaller downloads a Forge or NeoForge installer, checked against its
// Maven checksum, and runs it in the server's directory as the server.
func (c *Context) runInstaller(ctx context.Context, url string, java int) error {
	sum, err := c.sha1Of(ctx, url)
	if err != nil {
		return fmt.Errorf("looking up the installer's checksum: %w", err)
	}
	const installer = "vam2-installer.jar"
	if err := c.download(ctx, url, installer, checksum{"sha1", sum}); err != nil {
		return err
	}
	defer func() {
		_ = c.Files.Remove(installer)
		_ = c.Files.Remove(installer + ".log")
	}()
	if c.Run == nil {
		return fmt.Errorf("this node cannot run installers")
	}
	c.log("Running the installer with Java %d. This downloads the libraries and can take a few minutes.", java)
	if err := c.Run(ctx, RunSpec{Java: java, Args: []string{"-jar", installer, "--installServer"}}); err != nil {
		return fmt.Errorf("the installer failed: %w", err)
	}
	return nil
}

// useArgsFiles copies the launcher argument files a modern installer writes
// into its library directory to the server's root, where the egg's startup
// command looks for them.
func (c *Context) useArgsFiles(libraryDir string) bool {
	found := false
	for _, f := range []string{"unix_args.txt", "win_args.txt"} {
		src := libraryDir + "/" + f
		if !c.Files.Exists(src) {
			continue
		}
		if err := c.copyFile(src, f); err != nil {
			c.log("Could not copy %s: %v", f, err)
			continue
		}
		found = true
	}
	return found
}

func installForge(ctx context.Context, c *Context) (Result, error) {
	jar, err := c.jarFile("server.jar")
	if err != nil {
		return Result{}, err
	}
	mc, err := c.version("MC_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	buildType := c.variable("BUILD_TYPE", "recommended")
	if buildType != "recommended" && buildType != "latest" {
		return Result{}, fmt.Errorf("BUILD_TYPE must be recommended or latest, not %q", buildType)
	}

	var full string // "1.20.1-47.4.0"
	if fv := strings.TrimSpace(c.Vars["FORGE_VERSION"]); fv != "" {
		if !safeValue.MatchString(fv) {
			return Result{}, fmt.Errorf("FORGE_VERSION is not a valid version: %q", fv)
		}
		if strings.Contains(fv, "-") {
			full = fv
		} else if mc != "latest" {
			full = mc + "-" + fv
		} else {
			return Result{}, fmt.Errorf("set MC_VERSION when FORGE_VERSION is only the Forge build")
		}
	} else {
		var promos struct {
			Promos map[string]string `json:"promos"`
		}
		if err := c.getJSON(ctx, c.urls().ForgePromos, &promos); err != nil {
			return Result{}, fmt.Errorf("looking up Forge versions: %w", err)
		}
		if mc == "latest" {
			for k := range promos.Promos {
				if v, ok := strings.CutSuffix(k, "-latest"); ok && releaseVersion.MatchString(v) && (mc == "latest" || compareVersions(v, mc) > 0) {
					mc = v
				}
			}
		}
		v, ok := promos.Promos[mc+"-"+buildType]
		if !ok {
			v, ok = promos.Promos[mc+"-latest"]
			if ok && buildType == "recommended" {
				c.log("Forge has no recommended build for Minecraft %s yet; using the latest build", mc)
			}
		}
		if !ok || !safeValue.MatchString(v) {
			return Result{}, fmt.Errorf("forge has no build for Minecraft %s", mc)
		}
		full = mc + "-" + v
	}
	mc, _, _ = strings.Cut(full, "-")
	java := c.javaFor(ctx, mc)

	base := strings.TrimSuffix(c.urls().ForgeMaven, "/") + "/net/minecraftforge/forge/"
	// Forge for Minecraft 1.7 to 1.9 has the Minecraft version again at the end.
	var url string
	for _, v := range []string{full, full + "-" + mc} {
		u := fmt.Sprintf("%s%s/forge-%s-installer.jar", base, v, v)
		if _, err := c.sha1Of(ctx, u); err == nil {
			url, full = u, v
			break
		}
	}
	if url == "" {
		return Result{}, fmt.Errorf("forge %s has no installer to download", full)
	}
	c.log("Installing Forge %s", full)
	if err := c.runInstaller(ctx, url, java); err != nil {
		return Result{}, err
	}

	// Minecraft 1.17 and later: started with @unix_args.txt / @win_args.txt.
	if c.useArgsFiles("libraries/net/minecraftforge/forge/" + full) {
		return Result{Java: java}, nil
	}
	// Older versions: a server jar in the root, renamed to SERVER_JARFILE.
	for _, name := range []string{"forge-" + full + ".jar", "forge-" + full + "-universal.jar", "forge-" + full + "-shim.jar"} {
		if !c.Files.Exists(name) {
			continue
		}
		if name != jar {
			if c.Files.Exists(jar) {
				if err := c.Files.Remove(jar); err != nil {
					return Result{}, err
				}
			}
			if err := c.Files.Rename(name, jar); err != nil {
				return Result{}, err
			}
		}
		return Result{Java: java}, nil
	}
	return Result{}, fmt.Errorf("the Forge installer finished but left no server to start")
}

var mavenVersion = regexp.MustCompile(`<version>([^<]+)</version>`)

// neoForgePrefix is the start of the NeoForge versions for a Minecraft
// version: "1.21.1" is "21.1.", "1.21" is "21.0." and "26.4" is "26.4.0.".
func neoForgePrefix(mc string) string {
	p := strings.Split(mc, ".")
	if len(p) >= 2 && p[0] == "1" {
		minor := "0"
		if len(p) >= 3 {
			minor = p[2]
		}
		return p[1] + "." + minor + "."
	}
	if len(p) == 2 {
		p = append(p, "0")
	}
	return strings.Join(p, ".") + "."
}

// minecraftForNeoForge is the Minecraft version of a NeoForge version.
func minecraftForNeoForge(v string) string {
	p := strings.Split(strings.SplitN(v, "-", 2)[0], ".")
	if len(p) < 2 {
		return v
	}
	if major, err := strconv.Atoi(p[0]); err == nil && major < 26 {
		mc := "1." + p[0]
		if p[1] != "0" {
			mc += "." + p[1]
		}
		return mc
	}
	mc := p[0] + "." + p[1]
	if len(p) >= 4 && p[2] != "0" {
		mc += "." + p[2]
	}
	return mc
}

func installNeoForge(ctx context.Context, c *Context) (Result, error) {
	mc, err := c.version("MC_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	nv, err := c.version("NEOFORGE_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	base := strings.TrimSuffix(c.urls().NeoForgeMaven, "/") + "/net/neoforged/neoforge/"
	if nv == "latest" {
		b, err := c.getBytes(ctx, base+"maven-metadata.xml", 4<<20)
		if err != nil {
			return Result{}, fmt.Errorf("looking up NeoForge versions: %w", err)
		}
		var stable, beta string
		for _, m := range mavenVersion.FindAllStringSubmatch(string(b), -1) {
			v := m[1]
			if !safeValue.MatchString(v) || (mc != "latest" && !strings.HasPrefix(v, neoForgePrefix(mc))) {
				continue
			}
			if strings.Contains(v, "-") {
				if beta == "" || compareVersions(v, beta) > 0 {
					beta = v
				}
			} else if stable == "" || compareVersions(v, stable) > 0 {
				stable = v
			}
		}
		// Prefer a stable build, unless the newest Minecraft only has betas.
		nv = stable
		if nv == "" || (mc == "latest" && beta != "" && compareVersions(minecraftForNeoForge(beta), minecraftForNeoForge(stable)) > 0) {
			nv = beta
		}
		if nv == "" {
			return Result{}, fmt.Errorf("neoForge has no build for Minecraft %s", mc)
		}
	}
	mc = minecraftForNeoForge(nv)
	java := c.javaFor(ctx, mc)
	c.log("Installing NeoForge %s for Minecraft %s", nv, mc)
	if err := c.runInstaller(ctx, fmt.Sprintf("%s%s/neoforge-%s-installer.jar", base, nv, nv), java); err != nil {
		return Result{}, err
	}
	if !c.useArgsFiles("libraries/net/neoforged/neoforge/" + nv) {
		return Result{}, fmt.Errorf("the NeoForge installer finished but left no server to start")
	}
	return Result{Java: java}, nil
}
