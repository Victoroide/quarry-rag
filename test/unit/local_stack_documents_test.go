package unit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	// deletesVolumes matches the commands that delete the documents of a stack.
	deletesVolumes = regexp.MustCompile(`\bdown\b[^|;&` + "`" + `]*\s(-v|--volumes)\b|\bvolume (rm|prune)\b`)
	// removesSettings matches a command that removes the settings file.
	removesSettings = regexp.MustCompile(`(^|[^-\w])rm\s[^|;&]*\.env\.local`)
)

// deletionFaults lists the lines of a start page that delete documents without
// saying so, or that remove the only copy of the database password.
func deletionFaults(text string) []string {
	var faults []string
	for number, line := range strings.Split(text, "\n") {
		if deletesVolumes.MatchString(line) && (!strings.Contains(line, "delete") || !strings.Contains(line, "document")) {
			faults = append(faults, fmt.Sprintf("line %d deletes the volume and does not say that this deletes the documents", number+1))
		}
		if removesSettings.MatchString(line) {
			faults = append(faults, fmt.Sprintf("line %d removes .env.local", number+1))
		}
	}
	return faults
}

func TestReadmeNeverDeletesDocumentsWithoutSayingSo(t *testing.T) {
	require.Empty(t, deletionFaults(guideText(t, "README.md")))

	for _, bad := range []string{
		"Run the Compose command with `down -v` and start again.",
		"docker compose -f docker-compose.local.yml --env-file .env.local down -v",
		"docker compose --profile models down --rmi local --volumes",
		"docker volume rm quarry-local_pgdata",
		"(umask 077; rm -f .env.local; printf 'A=%s\\n' 1 > .env.local)",
		"rm .env.local",
	} {
		require.Len(t, deletionFaults(bad), 1, bad)
	}
	for _, good := range []string{
		"With `down -v` it deletes every document.",
		"run the start command with `down` in place of `up -d --wait`",
		"docker run --rm --env-file .env.local image",
	} {
		require.Empty(t, deletionFaults(good), good)
	}
}

// In the guides, the text above a command that deletes the volume names what it
// deletes and what keeps the documents instead.
func TestGuidesSayWhatKeepsTheDocumentsBeforeTheyDeleteThem(t *testing.T) {
	for _, name := range []string{"docs/deployment.md", "docs/development.md"} {
		above := ""
		for number, line := range strings.Split(guideText(t, name), "\n") {
			if regexp.MustCompile(`^#+ `).MatchString(line) {
				above = ""
			}
			if deletesVolumes.MatchString(line) {
				for _, word := range []string{"delete", "document", "keep"} {
					require.Contains(t, above, word, "%s:%d", name, number+1)
				}
			}
			above += line + "\n"
		}
	}
}

// The commands that write .env.local are pasted as a block or line by line, into
// bash or zsh. A file that exists holds the password of a database with documents.
func TestSettingsCommandsKeepAnExistingFile(t *testing.T) {
	readme := guideText(t, "README.md")
	settings := shellBlock(t, readme, "hex() {")
	second := strings.TrimSpace(regexp.MustCompile(`(?m)^ *printf 'COMPOSE_PROJECT_NAME=.*$`).FindString(readme))
	require.NotEmpty(t, second)
	offline := shellBlock(t, guideText(t, "docs/development.md"), "hex() {")
	const docker = "docker() { :; }\n"
	for _, guide := range []struct {
		name, commands string
		want           []string
	}{
		{"README", settings, []string{"QUARRY_POSTGRES_PASSWORD", "QUARRY_SERVICE_TOKEN", "QUARRY_IMAGE", "QUARRY_FAKE_MODE", "QUARRY_OPENAI_CHAT_MODEL", "QUARRY_OPENAI_EMBEDDING_MODEL", "QUARRY_EMBEDDING_DIMENSIONS"}},
		{"README with a second stack", settings + second + "\n", []string{"QUARRY_POSTGRES_PASSWORD", "COMPOSE_PROJECT_NAME", "QUARRY_SERVER_PORT"}},
		{"offline mode", offline, []string{"QUARRY_IMAGE", "QUARRY_POSTGRES_PASSWORD", "QUARRY_SERVICE_TOKEN"}},
	} {
		require.NotContains(t, guide.commands, "!", "an interactive shell can take it for a name from the history")
		for _, shell := range []string{"bash", "zsh"} {
			for _, pasted := range []string{"block", "lines"} {
				t.Run(guide.name+"/"+shell+"/"+pasted, func(t *testing.T) {
					if _, err := exec.LookPath(shell); err != nil {
						t.Skip(shell + " is not available")
					}
					run := func(dir, before string) string {
						// The shell reads its input line by line, and -c gives it all at once.
						command := exec.CommandContext(t.Context(), shell) // #nosec G204 -- shell of the table
						text := docker + before + guide.commands
						if pasted == "block" {
							command = exec.CommandContext(t.Context(), shell, "-c", text) // #nosec G204 -- commands of the guide with a stub
						} else {
							command.Stdin = strings.NewReader(text)
						}
						command.Dir = dir
						out, _ := command.CombinedOutput()
						return string(out)
					}

					dir := t.TempDir()
					file := filepath.Join(dir, ".env.local")
					run(dir, "image=\n")
					require.NoFileExists(t, file, "without an image nothing is written, so the commands can run again")

					out := run(dir, "image=quarry-rag:test\n")
					written, err := os.ReadFile(file) // #nosec G304 -- temporary directory
					require.NoError(t, err, out)
					for _, key := range guide.want {
						require.Len(t, regexp.MustCompile(`(?m)^`+key+`=.+$`).FindAllString(string(written), -1), 1, key)
					}
					info, err := os.Stat(file)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

					out = run(dir, "image=quarry-rag:other\n")
					after, err := os.ReadFile(file) // #nosec G304 -- temporary directory
					require.NoError(t, err)
					require.Equal(t, string(written), string(after))
					require.Contains(t, out, ".env.local exists and stays as it is.")
				})
			}
		}
	}
}

// The password of .env.local reaches the database through a pipe. An argument of a
// process can be read by other users of the machine.
func TestReadmeGivesTheDatabaseTheNewPasswordWithoutShowingIt(t *testing.T) {
	commands := shellBlock(t, guideText(t, "README.md"), `-c '\password rag'`)
	lines := strings.Split(strings.TrimSpace(commands), "\n")
	require.Len(t, lines, 2)
	require.True(t, strings.HasSuffix(lines[0], " stop app"), lines[0])

	const stub = "docker() { printf 'arguments: %s\\n' \"$*\"; case $* in *psql*) cat;; esac; }\n"
	for _, shell := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".env.local"), []byte("QUARRY_POSTGRES_PASSWORD=old\nQUARRY_IMAGE=a\nQUARRY_POSTGRES_PASSWORD=c0ffee\n"), 0o600))
		command := exec.CommandContext(t.Context(), shell, "-c", stub+commands) // #nosec G204 -- commands of the README with a stub
		command.Dir = dir
		out, err := command.CombinedOutput()
		require.NoError(t, err, string(out))
		got := strings.Split(strings.TrimSpace(string(out)), "\n")
		require.Len(t, got, 4, string(out))
		require.NotContains(t, got[0]+got[1], "c0ffee")
		// psql asks twice, and Compose takes the last value of a name.
		require.Equal(t, []string{"c0ffee", "c0ffee"}, got[2:])
	}
}

func guideText(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name))) // #nosec G304 -- fixed paths in the repository
	require.NoError(t, err)
	return string(data)
}

// shellBlock returns the one sh block of a guide that contains a text.
func shellBlock(t *testing.T, guide, text string) string {
	t.Helper()
	var found []string
	for _, block := range regexp.MustCompile("(?s)\n```sh\n(.*?\n)```\n").FindAllStringSubmatch(guide, -1) {
		if strings.Contains(block[1], text) {
			found = append(found, block[1])
		}
	}
	require.Len(t, found, 1, "blocks with %s", text)
	return found[0]
}
