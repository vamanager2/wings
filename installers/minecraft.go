package installers

import (
	"context"
	"crypto/sha1" //nolint:gosec // Mojang publishes SHA-1 checksums
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type mojangManifest struct {
	Latest struct {
		Release  string `json:"release"`
		Snapshot string `json:"snapshot"`
	} `json:"latest"`
	Versions []struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Sha1 string `json:"sha1"`
	} `json:"versions"`
}

type mojangVersion struct {
	JavaVersion struct {
		MajorVersion int `json:"majorVersion"`
	} `json:"javaVersion"`
	Downloads struct {
		Server struct {
			Sha1 string `json:"sha1"`
			URL  string `json:"url"`
		} `json:"server"`
	} `json:"downloads"`
}

// mojangVersionInfo returns Mojang's description of a Minecraft version
// ("latest" and "snapshot" name the newest ones) and its id.
func (c *Context) mojangVersionInfo(ctx context.Context, version string) (string, *mojangVersion, error) {
	var m mojangManifest
	if err := c.getJSON(ctx, c.urls().MojangManifest, &m); err != nil {
		return "", nil, fmt.Errorf("looking up Minecraft versions: %w", err)
	}
	switch version {
	case "latest", "release":
		version = m.Latest.Release
	case "snapshot":
		version = m.Latest.Snapshot
	}
	for _, v := range m.Versions {
		if v.ID != version {
			continue
		}
		b, err := c.getBytes(ctx, v.URL, 4<<20)
		if err != nil {
			return "", nil, fmt.Errorf("looking up Minecraft %s: %w", version, err)
		}
		sum := sha1.Sum(b) //nolint:gosec // checking a published checksum
		if v.Sha1 != "" && !strings.EqualFold(hex.EncodeToString(sum[:]), v.Sha1) {
			return "", nil, fmt.Errorf("the description of Minecraft %s is damaged", version)
		}
		var info mojangVersion
		if err := json.Unmarshal(b, &info); err != nil {
			return "", nil, fmt.Errorf("reading the description of Minecraft %s: %w", version, err)
		}
		return version, &info, nil
	}
	return "", nil, fmt.Errorf("there is no Minecraft version %q", version)
}

// javaFor returns the Java version a Minecraft version needs: Mojang's own
// answer if it can be had, otherwise a guess from the version number.
func (c *Context) javaFor(ctx context.Context, mc string) int {
	if _, info, err := c.mojangVersionInfo(ctx, mc); err == nil && info.JavaVersion.MajorVersion > 0 {
		return info.JavaVersion.MajorVersion
	}
	return guessJava(mc)
}

var mcVersionParts = regexp.MustCompile(`^(\d+)\.(\d+)(?:\.(\d+))?`)

// guessJava maps a Minecraft version to the Java version it needs.
func guessJava(mc string) int {
	m := mcVersionParts.FindStringSubmatch(mc)
	if m == nil {
		return 21
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	if major >= 26 { // year-based versions (26.1 and later)
		return 25
	}
	switch {
	case minor <= 16:
		return 8
	case minor == 17:
		return 16
	case minor < 20 || (minor == 20 && patch < 5):
		return 17
	default:
		return 21
	}
}

func installVanilla(ctx context.Context, c *Context) (Result, error) {
	want, err := c.version("VANILLA_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	jar, err := c.jarFile("server.jar")
	if err != nil {
		return Result{}, err
	}
	version, info, err := c.mojangVersionInfo(ctx, want)
	if err != nil {
		return Result{}, err
	}
	if info.Downloads.Server.URL == "" {
		return Result{}, fmt.Errorf("minecraft %s has no server download", version)
	}
	c.log("Installing Minecraft %s", version)
	if err := c.download(ctx, info.Downloads.Server.URL, jar, checksum{"sha1", info.Downloads.Server.Sha1}); err != nil {
		return Result{}, err
	}
	return Result{Java: info.JavaVersion.MajorVersion}, nil
}

// fillProject installs a PaperMC project (Paper, Velocity) from the Fill API.
func (c *Context) fillProject(ctx context.Context, project, versionVar, defaultJar string) (string, error) {
	want, err := c.version(versionVar, "latest")
	if err != nil {
		return "", err
	}
	build, err := c.version("BUILD_NUMBER", "latest")
	if err != nil {
		return "", err
	}
	jar, err := c.jarFile(defaultJar)
	if err != nil {
		return "", err
	}
	if v := strings.TrimSpace(c.Vars["DL_PATH"]); v != "" {
		c.log("DL_PATH is not used on this node; downloading from PaperMC instead")
	}
	base := strings.TrimSuffix(c.urls().PaperFill, "/") + "/v3/projects/" + project

	candidates := []string{want}
	if want == "latest" {
		var p struct {
			Versions map[string][]string `json:"versions"`
		}
		if err := c.getJSON(ctx, base, &p); err != nil {
			return "", fmt.Errorf("looking up %s versions: %w", project, err)
		}
		var all []string
		for _, vs := range p.Versions {
			for _, v := range vs {
				if releaseVersion.MatchString(v) {
					all = append(all, v)
				}
			}
		}
		sortVersionsDesc(all)
		if len(all) > 5 {
			all = all[:5]
		}
		candidates = all
	}

	type fillBuild struct {
		ID        int `json:"id"`
		Downloads map[string]struct {
			Name      string            `json:"name"`
			Checksums map[string]string `json:"checksums"`
			URL       string            `json:"url"`
		} `json:"downloads"`
	}
	for _, v := range candidates {
		var b fillBuild
		u := fmt.Sprintf("%s/versions/%s/builds/%s", base, v, build)
		if err := c.getJSON(ctx, u, &b); err != nil {
			if isNotFound(err) && want == "latest" {
				continue // a new version without builds yet
			}
			return "", fmt.Errorf("looking up %s %s build %s: %w", project, v, build, err)
		}
		d, ok := b.Downloads["server:default"]
		if !ok || d.URL == "" {
			return "", fmt.Errorf("%s %s build %d has no server download", project, v, b.ID)
		}
		c.log("Installing %s %s build %d", project, v, b.ID)
		if err := c.download(ctx, d.URL, jar, checksum{"sha256", d.Checksums["sha256"]}); err != nil {
			return "", err
		}
		return v, nil
	}
	return "", fmt.Errorf("no %s version has a build to download", project)
}

func sortVersionsDesc(vs []string) {
	for i := 1; i < len(vs); i++ {
		for j := i; j > 0 && compareVersions(vs[j], vs[j-1]) > 0; j-- {
			vs[j], vs[j-1] = vs[j-1], vs[j]
		}
	}
}

func installPaper(ctx context.Context, c *Context) (Result, error) {
	v, err := c.fillProject(ctx, "paper", "MINECRAFT_VERSION", "server.jar")
	if err != nil {
		return Result{}, err
	}
	return Result{Java: c.javaFor(ctx, v)}, nil
}

func installVelocity(ctx context.Context, c *Context) (Result, error) {
	if _, err := c.fillProject(ctx, "velocity", "VELOCITY_VERSION", "velocity.jar"); err != nil {
		return Result{}, err
	}
	return Result{Java: 21}, nil
}

func installPurpur(ctx context.Context, c *Context) (Result, error) {
	want, err := c.version("MINECRAFT_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	build, err := c.version("BUILD_NUMBER", "latest")
	if err != nil {
		return Result{}, err
	}
	jar, err := c.jarFile("server.jar")
	if err != nil {
		return Result{}, err
	}
	base := strings.TrimSuffix(c.urls().Purpur, "/") + "/v2/purpur"
	version := want
	if want == "latest" {
		var p struct {
			Metadata struct {
				Current string `json:"current"`
			} `json:"metadata"`
		}
		if err := c.getJSON(ctx, base, &p); err != nil {
			return Result{}, fmt.Errorf("looking up Purpur versions: %w", err)
		}
		if !safeValue.MatchString(p.Metadata.Current) {
			return Result{}, fmt.Errorf("purpur did not name its current version")
		}
		version = p.Metadata.Current
	}
	var b struct {
		Build  string `json:"build"`
		Result string `json:"result"`
		MD5    string `json:"md5"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("%s/%s/%s", base, version, build), &b); err != nil {
		return Result{}, fmt.Errorf("looking up Purpur %s build %s: %w", version, build, err)
	}
	if !safeValue.MatchString(b.Build) {
		return Result{}, fmt.Errorf("purpur %s has no build %s", version, build)
	}
	if b.Result != "" && b.Result != "SUCCESS" {
		return Result{}, fmt.Errorf("purpur %s build %s failed to build; choose another build", version, b.Build)
	}
	c.log("Installing Purpur %s build %s", version, b.Build)
	if err := c.download(ctx, fmt.Sprintf("%s/%s/%s/download", base, version, b.Build), jar, checksum{"md5", b.MD5}); err != nil {
		return Result{}, err
	}
	return Result{Java: c.javaFor(ctx, version)}, nil
}

func installFabric(ctx context.Context, c *Context) (Result, error) {
	jar, err := c.jarFile("server.jar")
	if err != nil {
		return Result{}, err
	}
	base := strings.TrimSuffix(c.urls().FabricMeta, "/") + "/v2/versions"
	type entry struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	}
	pick := func(variable, list, what string) (string, error) {
		v, err := c.version(variable, "latest")
		if err != nil || v != "latest" {
			return v, err
		}
		var es []entry
		if err := c.getJSON(ctx, base+"/"+list, &es); err != nil {
			return "", fmt.Errorf("looking up Fabric %s versions: %w", what, err)
		}
		for _, e := range es {
			if e.Stable && safeValue.MatchString(e.Version) {
				return e.Version, nil
			}
		}
		return "", fmt.Errorf("fabric lists no stable %s version", what)
	}
	mc, err := pick("MC_VERSION", "game", "Minecraft")
	if err != nil {
		return Result{}, err
	}
	loader, err := pick("FABRIC_LOADER", "loader", "loader")
	if err != nil {
		return Result{}, err
	}
	installer, err := pick("FABRIC_INSTALLER", "installer", "installer")
	if err != nil {
		return Result{}, err
	}
	c.log("Installing Fabric loader %s for Minecraft %s", loader, mc)
	u := fmt.Sprintf("%s/loader/%s/%s/%s/server/jar", base, mc, loader, installer)
	if err := c.download(ctx, u, jar, checksum{}); err != nil {
		return Result{}, err
	}
	return Result{Java: c.javaFor(ctx, mc)}, nil
}
