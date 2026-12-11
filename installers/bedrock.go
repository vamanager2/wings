package installers

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// bedrockKeep are the settings files a Bedrock update leaves alone.
var bedrockKeep = map[string]bool{
	"server.properties": true,
	"allowlist.json":    true,
	"whitelist.json":    true,
	"permissions.json":  true,
}

// maxUnpacked bounds what an archive may unpack to.
const maxUnpacked = 4 << 30

func installBedrock(ctx context.Context, c *Context) (Result, error) {
	v, err := c.version("BEDROCK_VERSION", "latest")
	if err != nil {
		return Result{}, err
	}
	kind, dir := "serverBedrockLinux", "bin-linux"
	if c.Windows {
		kind, dir = "serverBedrockWindows", "bin-win"
	}
	files := strings.TrimSuffix(c.urls().BedrockFiles, "/")
	url := fmt.Sprintf("%s/%s/bedrock-server-%s.zip", files, dir, v)
	if v == "latest" {
		var links struct {
			Result struct {
				Links []struct {
					DownloadType string `json:"downloadType"`
					DownloadURL  string `json:"downloadUrl"`
				} `json:"links"`
			} `json:"result"`
		}
		if err := c.getJSON(ctx, c.urls().BedrockLinks, &links); err != nil {
			return Result{}, fmt.Errorf("looking up the Bedrock server version: %w", err)
		}
		url = ""
		for _, l := range links.Result.Links {
			if l.DownloadType == kind && (strings.HasPrefix(l.DownloadURL, "https://") || strings.HasPrefix(l.DownloadURL, files+"/")) {
				url = l.DownloadURL
			}
		}
		if url == "" {
			return Result{}, fmt.Errorf("minecraft.net lists no %s download", kind)
		}
	}
	c.log("Downloading %s", path.Base(url))

	if err := os.MkdirAll(c.TempDir, 0o750); err != nil {
		return Result{}, err
	}
	tmp, err := os.CreateTemp(c.TempDir, "bedrock-*.zip")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	body, err := c.open(ctx, url)
	if err != nil {
		return Result{}, fmt.Errorf("downloading the Bedrock server: %w", err)
	}
	n, err := io.Copy(tmp, io.LimitReader(body, maxDownload+1))
	body.Close()
	if err != nil {
		return Result{}, fmt.Errorf("downloading the Bedrock server: %w", err)
	}
	if n > maxDownload {
		return Result{}, fmt.Errorf("the Bedrock server download is too large")
	}

	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return Result{}, fmt.Errorf("the Bedrock server download is not a zip file: %w", err)
	}
	c.log("Unpacking the Bedrock server")
	var total int64
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, `\`, "/")
		clean := path.Clean(name)
		if f.FileInfo().IsDir() || !f.Mode().IsRegular() {
			continue
		}
		if clean != name || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, ":") {
			return Result{}, fmt.Errorf("the Bedrock server download contains an unsafe path %q", f.Name)
		}
		if bedrockKeep[clean] && c.Files.Exists(clean) {
			continue
		}
		total += int64(f.UncompressedSize64) //nolint:gosec // bounded below
		if total > maxUnpacked || f.UncompressedSize64 > maxUnpacked {
			return Result{}, fmt.Errorf("the Bedrock server download unpacks to too much data")
		}
		r, err := f.Open()
		if err != nil {
			return Result{}, err
		}
		err = c.Files.Write(clean, io.LimitReader(r, int64(f.UncompressedSize64))) //nolint:gosec // bounded above
		r.Close()
		if err != nil {
			return Result{}, fmt.Errorf("unpacking %s: %w", clean, err)
		}
	}
	if c.Windows && !vcRuntimePresent() {
		c.log("The Bedrock server needs the Microsoft Visual C++ runtime, which this PC does not have yet. " +
			"The node installs it in the background; if the server does not start, run the node's Setup again.")
	}
	return Result{}, nil
}

// vcRuntimePresent reports whether Windows has the Visual C++ runtime DLLs the
// Windows Bedrock server loads (VCRUNTIME140.dll, VCRUNTIME140_1.dll, MSVCP140.dll).
func vcRuntimePresent() bool {
	sys := filepath.Join(os.Getenv("SystemRoot"), "System32")
	for _, dll := range []string{"vcruntime140.dll", "vcruntime140_1.dll", "msvcp140.dll"} {
		if _, err := os.Stat(filepath.Join(sys, dll)); err != nil {
			return false
		}
	}
	return true
}
