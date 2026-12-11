package winnode

// VCRuntime is the installer of the Microsoft Visual C++ 2015-2022 runtime (x64),
// 14.44.35211, from Microsoft's download server (the URL holds its SHA-256). The
// Windows build of the Bedrock Dedicated Server needs it (VCRUNTIME140.dll,
// VCRUNTIME140_1.dll, MSVCP140.dll) and Windows does not include it, so the node
// installs it when it is missing. Microsoft allows redistributing it, but
// downloading it keeps the installer small, as for the relay agents.
var VCRuntime = Agent{
	Name:   "VC_redist.x64.exe",
	URL:    "https://download.visualstudio.microsoft.com/download/pr/3d45ef10-4d79-4d96-ba6f-3b0615ee9602/CC0FF0EB1DC3F5188AE6300FAEF32BF5BEEBA4BDD6E8E445A9184072096B713B/VC_redist.x64.exe",
	SHA256: "cc0ff0eb1dc3f5188ae6300faef32bf5beeba4bdd6e8e445a9184072096b713b",
}

// vcRuntimeExitOK reports whether the VC++ installer's exit code means the
// runtime is installed: 0, 3010 (installed, a restart finishes replacing files
// that were in use) or 1638 (a newer version is installed already).
func vcRuntimeExitOK(code int) bool { return code == 0 || code == 3010 || code == 1638 }
