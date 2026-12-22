// This file maps the home directory of the API contract, /home/user, to the
// real home directory of the sandbox.
//
// A sandbox has no mount namespace, so its real home is a directory of its
// own on the host. Clients still use /home/user. The mapping is for
// compatibility only: the sandbox policy, not this code, keeps a sandbox out
// of other directories.

package daemon

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// ContractHome is the home directory that the API documents.
const ContractHome = "/home/user"

var (
	errHomeNotShortestAbsolute = errors.New("the home must be an absolute path in its shortest form")
	errHomeUnsafeCharacter     = errors.New("the home must contain only letters, digits and the characters / . _ -")
)

// homeMapping is the current mapping. A nil pointer means the real home is
// ContractHome.
var homeMapping atomic.Pointer[homeConfig]

type homeConfig struct {
	realHome string
	// rewriteCommands also maps ContractHome in command text.
	rewriteCommands bool
	// rewriteOutput maps the real home in the output of commands back to
	// ContractHome.
	rewriteOutput bool
}

// SetHome makes realHome the home directory of the sandbox. An empty realHome
// or ContractHome removes the mapping.
func SetHome(realHome string, rewriteCommands, rewriteOutput bool) error {
	if realHome == "" || realHome == ContractHome {
		homeMapping.Store(nil)
		return nil
	}
	if !filepath.IsAbs(realHome) || filepath.Clean(realHome) != realHome {
		return fmt.Errorf("%w: %q", errHomeNotShortestAbsolute, realHome)
	}
	// The home goes into command text without quotes.
	for _, r := range realHome {
		if !isPathNameRune(r) && r != '/' {
			return fmt.Errorf("%w: %q", errHomeUnsafeCharacter, realHome)
		}
	}
	homeMapping.Store(&homeConfig{realHome: realHome, rewriteCommands: rewriteCommands, rewriteOutput: rewriteOutput})
	return nil
}

// homeDirectory returns the real home directory of the sandbox.
func homeDirectory() string {
	if mapping := homeMapping.Load(); mapping != nil {
		return mapping.realHome
	}
	return ContractHome
}

// toRealPath maps an absolute, clean path below ContractHome to the real
// home. Other paths stay as they are.
func toRealPath(path string) string {
	mapping := homeMapping.Load()
	if mapping == nil {
		return path
	}
	if path == ContractHome {
		return mapping.realHome
	}
	if rest, found := strings.CutPrefix(path, ContractHome+"/"); found {
		return mapping.realHome + "/" + rest
	}
	return path
}

// contractHomeBelow reports whether directory is above ContractHome while
// the home is mapped. It returns ContractHome relative to directory.
func contractHomeBelow(directory string) (string, bool) {
	if homeMapping.Load() == nil {
		return "", false
	}
	if directory == "/" {
		return strings.TrimPrefix(ContractHome, "/"), true
	}
	return strings.CutPrefix(ContractHome, directory+"/")
}

// defaultListDirectory is the directory a list request gets when it names
// none. A mapped sandbox cannot read "/", so it gets its home.
func defaultListDirectory() string {
	if homeMapping.Load() == nil {
		return "/"
	}
	return ContractHome
}

// toContractText replaces the real home in text with ContractHome, so the
// message of an error names the path of the request. A longer path that only
// starts like the real home, or that has the real home in its middle, stays
// as it is.
func toContractText(text string) string {
	mapping := homeMapping.Load()
	if mapping == nil {
		return text
	}
	return realHomeToContract(text, mapping.realHome)
}

func realHomeToContract(text, realHome string) string {
	if !strings.Contains(text, realHome) {
		return text
	}
	var builder strings.Builder
	builder.Grow(len(text))
	for position := 0; position < len(text); {
		index := strings.Index(text[position:], realHome)
		if index < 0 {
			builder.WriteString(text[position:])
			break
		}
		start := position + index
		end := start + len(realHome)
		builder.WriteString(text[position:start])
		before := start == 0 || !continuesPath(text[start-1])
		after := end == len(text) || !isPathNameRune(rune(text[end]))
		if before && after {
			builder.WriteString(ContractHome)
		} else {
			builder.WriteString(realHome)
		}
		position = end
	}
	return builder.String()
}

// rewriteOutput maps the real home in the output of a command to ContractHome,
// if the mapping asks for it. A client that reads its home from the output,
// as n8n does with "echo $HOME", then gets the path that requests use.
func rewriteOutput(text string) string {
	mapping := homeMapping.Load()
	if mapping == nil || !mapping.rewriteOutput {
		return text
	}
	return realHomeToContract(text, mapping.realHome)
}

// rewriteCommand maps ContractHome in the text of a command, if the mapping
// asks for it.
func rewriteCommand(command string) string {
	mapping := homeMapping.Load()
	if mapping == nil || !mapping.rewriteCommands {
		return command
	}
	return rewriteHomeInText(command, mapping.realHome)
}

// rewriteEnvValue maps ContractHome in the value of an environment variable.
func rewriteEnvValue(value string) string {
	mapping := homeMapping.Load()
	if mapping == nil {
		return value
	}
	return rewriteHomeInText(value, mapping.realHome)
}

// rewriteHomeInText replaces each ContractHome in text that is a full path
// prefix: the text before it does not continue a path, and the text after it
// starts a new path element or ends the path. So /home/username and
// /mnt/home/user stay as they are.
func rewriteHomeInText(text, realHome string) string {
	if !strings.Contains(text, ContractHome) {
		return text
	}
	var builder strings.Builder
	builder.Grow(len(text) + len(realHome))
	for position := 0; position < len(text); {
		index := strings.Index(text[position:], ContractHome)
		if index < 0 {
			builder.WriteString(text[position:])
			break
		}
		start := position + index
		end := start + len(ContractHome)
		builder.WriteString(text[position:start])
		before := start == 0 || !continuesPath(text[start-1])
		after := end == len(text) || !isPathNameRune(rune(text[end]))
		if before && after {
			builder.WriteString(realHome)
		} else {
			builder.WriteString(ContractHome)
		}
		position = end
	}
	return builder.String()
}

// continuesPath reports whether b before a slash makes the slash part of a
// longer path.
func continuesPath(b byte) bool {
	return b == '/' || isPathNameRune(rune(b))
}

// isPathNameRune reports whether r is a usual character of a file name.
// Bytes of a multi-byte character count as one, so such a name is not cut.
func isPathNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '_', r == '-':
		return true
	}
	return r >= 0x80
}
