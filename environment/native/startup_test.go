package native

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const forgeStartup = `java -Xms128M -XX:MaxRAMPercentage=95.0 -Dterminal.jline=false -Dterminal.ansi=true $( [[  ! -f unix_args.txt ]] && printf %s "-jar {{SERVER_JARFILE}}" || printf %s "@unix_args.txt" )`

func TestParseStartupPaper(t *testing.T) {
	spec, err := ParseStartup(`java -Xms128M -XX:MaxRAMPercentage=95.0 -Dterminal.jline=false -Dterminal.ansi=true -jar {{SERVER_JARFILE}}`,
		map[string]string{"SERVER_JARFILE": "server.jar"}, func(string) bool { return false }, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-Xms128M", "-XX:MaxRAMPercentage=95.0", "-Dterminal.jline=false", "-Dterminal.ansi=true", "-jar", "server.jar"}
	if spec.Program != "java" || !slices.Equal(spec.Args, want) {
		t.Fatalf("got %q %q", spec.Program, spec.Args)
	}
}

func TestParseStartupForgeIdiom(t *testing.T) {
	env := map[string]string{"SERVER_JARFILE": "server.jar"}

	// Before 1.17 there is no arguments file: run the jar.
	spec, err := ParseStartup(forgeStartup, env, func(string) bool { return false }, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.Args[len(spec.Args)-2:]; !slices.Equal(got, []string{"-jar", "server.jar"}) {
		t.Fatalf("got %q", spec.Args)
	}

	// 1.17+: the Windows arguments file is checked and used.
	var checked string
	spec, err = ParseStartup(forgeStartup, env, func(n string) bool { checked = n; return true }, true)
	if err != nil {
		t.Fatal(err)
	}
	if checked != "win_args.txt" {
		t.Fatalf("checked %q", checked)
	}
	if last := spec.Args[len(spec.Args)-1]; last != "@win_args.txt" {
		t.Fatalf("got %q", spec.Args)
	}

	// On Linux the Unix file stays.
	spec, _ = ParseStartup(forgeStartup, env, func(string) bool { return true }, false)
	if last := spec.Args[len(spec.Args)-1]; last != "@unix_args.txt" {
		t.Fatalf("got %q", spec.Args)
	}
}

func TestParseStartupQuotesAndVariables(t *testing.T) {
	spec, err := ParseStartup(`java "-Dname=My Server" '-Dx=$NOPE' -Dmem=${SERVER_MEMORY}M -jar {{ JAR }}`,
		map[string]string{"SERVER_MEMORY": "2048", "JAR": "paper 1.21.jar"}, func(string) bool { return false }, true)
	if err != nil {
		t.Fatal(err)
	}
	// Variables are expanded before splitting, like the image entrypoint does,
	// so a value with a space becomes two words unless the command quotes it.
	want := []string{"-Dname=My Server", "-Dx=", "-Dmem=2048M", "-jar", "paper", "1.21.jar"}
	if !slices.Equal(spec.Args, want) {
		t.Fatalf("got %q", spec.Args)
	}
}

func TestParseStartupRefusesShell(t *testing.T) {
	for _, s := range []string{
		"java -jar server.jar; rm -rf /",
		"java -jar server.jar && echo hi",
		"java -jar $(cat x)",
		"java -jar `x`",
		"./start.sh > log.txt",
		"cat a | java",
	} {
		if _, err := ParseStartup(s, nil, func(string) bool { return false }, true); !errors.Is(err, ErrNeedsShell) {
			t.Errorf("%q: got %v", s, err)
		}
	}
	if _, err := ParseStartup(`java "unterminated`, nil, nil, true); err == nil {
		t.Error("unterminated quote accepted")
	}
	// The idiom may not probe files outside the server directory.
	if _, err := ParseStartup(`java $( [[ -f ../../x ]] && printf %s "a" || printf %s "b" )`, nil, func(string) bool { return true }, true); err == nil {
		t.Error("file check outside the server directory accepted")
	}
}

func TestJavaVersionForImage(t *testing.T) {
	cases := map[string]int{
		"ghcr.io/pterodactyl/yolks:java_21": 21,
		"ghcr.io/pterodactyl/yolks:java_8":  8,
		"ghcr.io/parkervcp/yolks:java_17":   17,
		"eclipse-temurin:25-jre":            25,
		"openjdk:11":                        11,
		"ghcr.io/pterodactyl/yolks:debian":  21,
		"ghcr.io/java_9000/yolks:java_16":   16,
		"":                                  21,
	}
	for img, want := range cases {
		if got := JavaVersionForImage(img, 21); got != want {
			t.Errorf("%q: got %d, want %d", img, got, want)
		}
	}
}

func TestResolveProgram(t *testing.T) {
	dir := t.TempDir()
	java := func() (string, error) { return "/runtimes/java-21/bin/java", nil }

	if p, err := ResolveProgram("java", dir, true, java); err != nil || p != "/runtimes/java-21/bin/java" {
		t.Fatalf("java: %q %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bedrock_server.exe"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if p, err := ResolveProgram("./bedrock_server", dir, true, java); err != nil || p != filepath.Join(dir, "bedrock_server.exe") {
		t.Fatalf("bedrock: %q %v", p, err)
	}
	for _, bad := range []string{"bash", "/bin/sh", "./../outside", "./missing", "cmd.exe", `C:\Windows\System32\cmd.exe`} {
		if _, err := ResolveProgram(bad, dir, true, java); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
