package native

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ErrNeedsShell is returned for a startup command that only a shell can run.
// Native nodes run the program directly, without a shell.
var ErrNeedsShell = errors.New("this startup command needs a shell; run the server on a Linux node or simplify the startup command")

var (
	placeholder = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\}\}`)

	// argsFileChoice is the idiom the Forge egg (and ours, for NeoForge) uses to
	// pick between a jar and a JVM arguments file:
	//   $( [[ ! -f unix_args.txt ]] && printf %s "-jar server.jar" || printf %s "@unix_args.txt" )
	argsFileChoice = regexp.MustCompile(`\$\(\s*\[\[\s*(!\s*)?-f\s+("[^"]*"|'[^']*'|\S+)\s*\]\]\s*&&\s*printf\s+%s\s+("[^"]*"|'[^']*'|\S+)\s*\|\|\s*printf\s+%s\s+("[^"]*"|'[^']*'|\S+)\s*\)`)

	javaVersion = regexp.MustCompile(`(?i)(?:java|jdk|jre|temurin|openjdk)[_:-]?v?(\d{1,2})\b`)
)

// shellOnly are the characters and words that only make sense to a shell.
var shellOnly = []string{"$(", "`", "|", "&&", "||", ";", ">", "<", "\n"}

// CommandSpec is a startup command resolved for a native node.
type CommandSpec struct {
	// Program is "java", or a path inside the server directory.
	Program string
	Args    []string
}

// ParseStartup turns a server's startup command into a program and its
// arguments, the way the Docker images' entrypoint would after expanding it:
// {{VARIABLE}} and ${VARIABLE} are replaced from env, the Forge arguments
// file idiom is evaluated, and the result is split into words. exists reports
// whether a file exists in the server directory. On Windows, Forge's
// unix_args.txt is replaced by win_args.txt.
func ParseStartup(startup string, env map[string]string, exists func(string) bool, windows bool) (CommandSpec, error) {
	s := placeholder.ReplaceAllStringFunc(startup, func(m string) string {
		return env[placeholder.FindStringSubmatch(m)[1]]
	})

	var choiceErr error
	s = argsFileChoice.ReplaceAllStringFunc(s, func(m string) string {
		g := argsFileChoice.FindStringSubmatch(m)
		negate := g[1] != ""
		file := argsFileName(unquote(g[2]), windows)
		ifTrue, ifFalse := unquote(g[3]), unquote(g[4])
		if !localName(file) {
			choiceErr = fmt.Errorf("startup command checks a file outside the server directory: %s", file)
			return ""
		}
		present := exists(file)
		if present != negate {
			return ifTrue
		}
		return ifFalse
	})
	if choiceErr != nil {
		return CommandSpec{}, choiceErr
	}

	s = os.Expand(s, func(k string) string {
		if k == "$" {
			return "$"
		}
		return env[k]
	})
	for _, bad := range shellOnly {
		if strings.Contains(s, bad) {
			return CommandSpec{}, ErrNeedsShell
		}
	}

	words, err := splitWords(s)
	if err != nil {
		return CommandSpec{}, err
	}
	if len(words) == 0 {
		return CommandSpec{}, errors.New("the startup command is empty")
	}
	for i, w := range words {
		if strings.HasPrefix(w, "@") {
			words[i] = "@" + argsFileName(w[1:], windows)
		}
	}
	return CommandSpec{Program: words[0], Args: words[1:]}, nil
}

// argsFileName maps Forge's Unix arguments file to the Windows one.
func argsFileName(name string, windows bool) string {
	if !windows {
		return name
	}
	dir, base := filepath.Split(name)
	if base == "unix_args.txt" {
		return dir + "win_args.txt"
	}
	return name
}

// localName reports whether name is a relative path that stays inside the
// server directory.
func localName(name string) bool {
	return name != "" && filepath.IsLocal(filepath.FromSlash(name))
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// splitWords splits a command line into words like a POSIX shell does for
// plain words: whitespace separates words, single quotes keep everything
// literally, double quotes keep spaces and allow \" and \\, and a backslash
// outside quotes escapes the next character.
func splitWords(s string) ([]string, error) {
	var (
		words   []string
		cur     strings.Builder
		inWord  bool
		quote   rune
		escaped bool
	)
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escaped = true
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			escaped, inWord = true, true
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("the startup command has an unfinished quote or escape")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// JavaVersionForImage returns the Java feature version an egg's Docker image
// stands for ("ghcr.io/pterodactyl/yolks:java_21" is 21), or def if the image
// does not name one.
func JavaVersionForImage(image string, def int) int {
	tag := image
	if i := strings.LastIndex(tag, "/"); i >= 0 {
		tag = tag[i+1:]
	}
	m := javaVersion.FindStringSubmatch(tag)
	if m == nil {
		return def
	}
	v, err := strconv.Atoi(m[1])
	if err != nil || v < 8 {
		return def
	}
	return v
}

// ResolveProgram turns the program of a startup command into the executable to
// run. "java" is resolved by java (the managed Java runtimes); a relative
// path such as ./bedrock_server must be a file inside dir, and on Windows
// ".exe" is added when the file has no extension.
func ResolveProgram(program, dir string, windows bool, java func() (string, error)) (string, error) {
	switch strings.ToLower(program) {
	case "java", "java.exe":
		return java()
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(program, "./"), ".\\")
	if rel == program && !strings.ContainsAny(program, `/\`) {
		return "", fmt.Errorf("%q is not available on this node: only java and programs inside the server directory can be started", program)
	}
	if !localName(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("%q is outside the server directory", program)
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if windows && filepath.Ext(p) == "" {
		p += ".exe"
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("%s was not found in the server directory; reinstall the server", filepath.Base(p))
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", filepath.Base(p))
	}
	return p, nil
}
