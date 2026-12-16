package postgres

import (
	"strings"
	"unicode/utf8"
)

// serverSwitchesWithArgument lists the PostgreSQL server switches that take an
// argument. PostgreSQL reads the options startup parameter with the option
// string "B:bC:c:D:d:EeFf:h:ijk:lN:nOPp:r:S:sTt:v:W:-:".
const serverSwitchesWithArgument = "BCcDdfhkNprStvW-"

// isCSpace reports whether c is whitespace in the C locale, which is how the
// server splits the options startup parameter into words.
func isCSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// splitServerOptions splits the options startup parameter into words as the
// server does: at unescaped C whitespace (space, \t, \n, \v, \f, \r), with a
// backslash taking the next byte literally. A trailing lone backslash is
// dropped; when it is the whole word, the word is kept empty, as the server
// keeps it.
func splitServerOptions(options string) []string {
	var words []string
	var word strings.Builder
	for i := 0; i < len(options); {
		for i < len(options) && isCSpace(options[i]) {
			i++
		}
		if i == len(options) {
			break
		}
		word.Reset()
		escaped := false
		for ; i < len(options); i++ {
			c := options[i]
			if isCSpace(c) && !escaped {
				break
			}
			if c == '\\' && !escaped {
				escaped = true
				continue
			}
			escaped = false
			word.WriteByte(c)
		}
		words = append(words, word.String())
	}
	return words
}

// serverOptionsSet reports whether the options startup parameter sets the
// setting name with -c or --, read as the server reads its switches: grouped
// switches, an argument attached to its switch or in the next word, and
// setting names compared in ASCII lowercase with "-" read as "_". A word that
// is only "-" is the "-" switch, whose argument is the next word, as servers
// built with BSD getopt or PostgreSQL's own getopt (macOS, FreeBSD, Windows)
// read it; servers built with glibc or musl refuse the connection instead.
// Words after "--" are not read, and any other word that does not start with
// "-" is skipped; the server refuses the connection in both cases.
//
// A name given without "=" counts as set. The server refuses that connection
// as well, because the setting requires a value.
//
// The server splits options with isspace in the locale of the database, and
// some locales also split at bytes from 0x80: UTF-8 locales on macOS split at
// 0xA0, the second byte of "à". The setting counts as set only when no such
// split can change how the server reads the switches before it, as
// readServerOptions checks; otherwise it counts as not set and the client keeps
// its default.
func serverOptionsSet(options, name string) bool {
	set, splitProof := readServerOptions(splitServerOptions(options), name)
	return set && splitProof
}

// readServerOptions reads words as serverOptionsSet describes and reports
// whether they set name. splitProof reports whether every word and argument
// read up to that switch keeps its reading when the server also splits at any
// bytes from 0x80: no switch letter is such a byte, and every other word and
// every argument keeps its first byte and has no "-" right after such a byte.
// A split then only shortens a word or adds words that do not start with "-",
// which the server refuses.
func readServerOptions(words []string, name string) (set, splitProof bool) {
	splitProof = true
	for i := 0; i < len(words); i++ {
		word := words[i]
		if word == "--" {
			return false, splitProof
		}
		var switches string
		switch {
		case word == "-":
			switches = "-"
		case len(word) < 2 || word[0] != '-':
			splitProof = splitProof && keepsReading(word)
			continue
		default:
			switches = word[1:]
		}
		for k := 0; k < len(switches); k++ {
			flag := switches[k]
			if flag >= utf8.RuneSelf {
				splitProof = false
			}
			if strings.IndexByte(serverSwitchesWithArgument, flag) < 0 {
				continue
			}
			argument, found := switches[k+1:], true
			if argument == "" {
				if i+1 < len(words) {
					i++
					argument = words[i]
				} else {
					found = false
				}
			}
			if found {
				splitProof = splitProof && keepsReading(argument)
			}
			if found && (flag == 'c' || flag == '-') {
				setting, _, _ := strings.Cut(argument, "=")
				if serverSettingName(setting) == name {
					return true, splitProof
				}
			}
			break
		}
	}
	return false, splitProof
}

// keepsReading reports whether text keeps its reading when the server also
// splits it at bytes from 0x80: its first byte is below 0x80, and no "-"
// follows such a byte.
func keepsReading(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf && (i == 0 || i+1 < len(text) && text[i+1] == '-') {
			return false
		}
	}
	return true
}

// serverSettingName normalizes a setting name from a server switch as the
// server compares it: "-" read as "_", ASCII letters in lowercase.
func serverSettingName(setting string) string {
	return asciiLower(strings.ReplaceAll(setting, "-", "_"))
}
