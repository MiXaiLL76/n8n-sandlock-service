// Package settingsfile reads the optional YAML file that holds the settings
// of the sandboxes. Each key of the file stands for an environment variable,
// so a value has the same rules in the two places. A variable that the
// environment sets wins over the file.
package settingsfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	// PathVariable names the file. When it is set, the file must exist.
	PathVariable = "SANDBOX_SANDLOCK_CONFIG_FILE"
	// DefaultPath is the file that is read when PathVariable is not set. This
	// file does not have to exist.
	DefaultPath = "/etc/sandbox/sandlock.yaml"
)

// key is one setting of the file.
type key struct {
	// variable is the environment variable that gets the value.
	variable string
	// listSeparator joins the entries of a list into the value of the
	// variable. It is empty for a key that takes one value.
	listSeparator string
}

func single(variable string) key { return key{variable: variable} }

func list(variable, separator string) key {
	return key{variable: variable, listSeparator: separator}
}

// keysByPath has each key of the file, by its path from the root.
var keysByPath = map[string]key{
	"limits.memory_mb":      single("SANDBOX_RUNNER_DEFAULT_MEMORY_MB"),
	"limits.cpu_percent":    single("SANDBOX_RUNNER_DEFAULT_CPU_PERCENT"),
	"limits.pids_max":       single("SANDBOX_RUNNER_DEFAULT_PIDS_MAX"),
	"limits.capacity_total": single("SANDBOX_RUNNER_CAPACITY_TOTAL"),

	"files.template_dir":         single("SANDBOX_SANDLOCK_TEMPLATE_DIR"),
	"files.daemon_path":          single("SANDBOX_SANDLOCK_DAEMON_PATH"),
	"files.shared_dir":           single("SANDBOX_SANDLOCK_SHARED_DIR"),
	"files.readable_paths":       list("SANDBOX_SANDLOCK_READABLE_PATHS", ","),
	"files.rewrite_command_home": single("SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME"),
	"files.rewrite_output_home":  single("SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME"),

	"network.deny_private":  single("SANDBOX_SANDLOCK_NET_DENY_PRIVATE"),
	"network.deny_loopback": single("SANDBOX_SANDLOCK_NET_DENY_LOOPBACK"),
	"network.deny_exempt":   list("SANDBOX_SANDLOCK_NET_DENY_EXEMPT", ","),
	// A deny rule can have a port list with commas.
	"network.deny":       list("SANDBOX_SANDLOCK_NET_DENY", ";"),
	"network.allow_bind": list("SANDBOX_SANDLOCK_NET_ALLOW_BIND", ","),

	"daemon.exec_max_event_bytes": single("SANDBOX_EXEC_MAX_EVENT_BYTES"),
	"daemon.exec_retain":          single("SANDBOX_EXEC_RETAIN"),
	"daemon.log_level":            single("SANDBOX_DAEMON_LOG_LEVEL"),

	"code.max_memory_mb":      single("SANDBOX_RUNNER_CODE_MAX_MEMORY_MB"),
	"code.max_concurrency":    single("SANDBOX_API_CODE_MAX_CONCURRENCY"),
	"code.max_idle_timeout":   single("SANDBOX_API_CODE_MAX_IDLE_TIMEOUT"),
	"code.cpu_percent":        single("SANDBOX_RUNNER_CODE_CPU_PERCENT"),
	"code.memory_overhead_mb": single("SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB"),
	"code.daemon_path":        single("SANDBOX_SANDLOCK_CODE_DAEMON_PATH"),
	"code.runtime_dir":        single("SANDBOX_SANDLOCK_CODE_RUNTIME_DIR"),

	"code.daemon.max_task_timeout":          single("CODE_DAEMON_MAX_TASK_TIMEOUT"),
	"code.daemon.max_input_bytes":           single("CODE_DAEMON_MAX_INPUT_BYTES"),
	"code.daemon.max_output_bytes":          single("CODE_DAEMON_MAX_OUTPUT_BYTES"),
	"code.daemon.max_files":                 single("CODE_DAEMON_MAX_FILES"),
	"code.daemon.output_ttl":                single("CODE_DAEMON_OUTPUT_TTL"),
	"code.daemon.max_retained_output_bytes": single("CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES"),
	"code.daemon.runtime_log_writes":        single("CODE_DAEMON_RUNTIME_LOG_WRITES"),
	"code.daemon.log_level":                 single("CODE_DAEMON_LOG_LEVEL"),
}

// value is the value that the file gives to one variable.
type value struct {
	text    string
	keyPath string
}

// Settings holds the values of a settings file. The zero value has none.
type Settings struct {
	path             string
	valuesByVariable map[string]value
}

// FromEnvironment reads the file that PathVariable names, or the file at
// DefaultPath when there is one.
func FromEnvironment() (Settings, error) {
	path := strings.TrimSpace(os.Getenv(PathVariable))
	required := path != ""
	if !required {
		path = DefaultPath
	}
	if !filepath.IsAbs(path) {
		return Settings{}, fmt.Errorf("%s must be an absolute path, got %q", PathVariable, path)
	}
	path = filepath.Clean(path)
	content, err := os.ReadFile(path) //nolint:gosec // The operator of the service names the file.
	if errors.Is(err, fs.ErrNotExist) && !required {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("settings file: %w", err)
	}
	return Parse(path, content)
}

// Parse reads the content of a settings file. path is for messages only.
func Parse(path string, content []byte) (Settings, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	var document, second yaml.Node
	if err := decoder.Decode(&document); err != nil && !errors.Is(err, io.EOF) {
		return Settings{}, fmt.Errorf("settings file %s: %w", path, err)
	}
	// The decoder reads one document for each call. More documents would be
	// ignored with no message.
	if err := decoder.Decode(&second); !errors.Is(err, io.EOF) {
		return Settings{}, fmt.Errorf("settings file %s: must hold one YAML document", path)
	}
	settings := Settings{path: path, valuesByVariable: map[string]value{}}
	// A file with comments only has no document.
	if len(document.Content) == 0 || isNull(document.Content[0]) {
		return settings, nil
	}
	if err := settings.readSection(document.Content[0], ""); err != nil {
		return Settings{}, fmt.Errorf("settings file %s: %w", path, err)
	}
	return settings, nil
}

// Path returns the path of the file, or "" when no file was read.
func (s Settings) Path() string { return s.path }

// Variables returns how many variables the file sets.
func (s Settings) Variables() int { return len(s.valuesByVariable) }

// Lookup returns the value that the file gives to a variable, and the key of
// the value. It has the signature of envvar.Fallback.
func (s Settings) Lookup(variable string) (text, origin string) {
	found, set := s.valuesByVariable[variable]
	if !set {
		return "", ""
	}
	return found.text, found.keyPath + " in " + s.path
}

// readSection reads the keys of a mapping. prefix is the path of the mapping
// with a dot at its end, or "" for the root.
func (s Settings) readSection(section *yaml.Node, prefix string) error {
	if section.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: %s must hold keys", section.Line, sectionName(prefix))
	}
	seen := map[string]struct{}{}
	// A mapping node holds its keys and values in turn.
	for index := 0; index+1 < len(section.Content); index += 2 {
		name, content := section.Content[index], section.Content[index+1]
		keyPath := prefix + name.Value
		if _, duplicate := seen[keyPath]; duplicate {
			return fmt.Errorf("line %d: key %q is set two times", name.Line, keyPath)
		}
		seen[keyPath] = struct{}{}

		setting, known := keysByPath[keyPath]
		switch {
		case known:
			text, err := setting.text(content)
			if err != nil {
				return fmt.Errorf("line %d: %s %w", content.Line, keyPath, err)
			}
			if text == "" {
				continue
			}
			s.valuesByVariable[setting.variable] = value{text: text, keyPath: keyPath}
		case !isSection(keyPath):
			return fmt.Errorf("line %d: unknown key %q", name.Line, keyPath)
		case isNull(content):
			// A section with all its keys commented out.
		default:
			if err := s.readSection(content, keyPath+"."); err != nil {
				return err
			}
		}
	}
	return nil
}

// text returns the value of the key as the text of an environment variable.
// It returns "" for a key with no value and for an empty list.
func (k key) text(content *yaml.Node) (string, error) {
	if isNull(content) {
		return "", nil
	}
	if k.listSeparator == "" {
		if content.Kind != yaml.ScalarNode {
			return "", errors.New("must be one value")
		}
		return strings.TrimSpace(content.Value), nil
	}
	if content.Kind != yaml.SequenceNode {
		return "", errors.New("must be a list")
	}
	entries := make([]string, 0, len(content.Content))
	for _, item := range content.Content {
		entry := strings.TrimSpace(item.Value)
		if item.Kind != yaml.ScalarNode || entry == "" || isNull(item) {
			return "", errors.New("must be a list of values that are not empty")
		}
		if strings.Contains(entry, k.listSeparator) {
			return "", fmt.Errorf("has the entry %q: an entry must not contain %q", entry, k.listSeparator)
		}
		entries = append(entries, entry)
	}
	return strings.Join(entries, k.listSeparator), nil
}

func isNull(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null"
}

// isSection tells if the path is the start of the path of a key.
func isSection(path string) bool {
	for keyPath := range keysByPath {
		if strings.HasPrefix(keyPath, path+".") {
			return true
		}
	}
	return false
}

func sectionName(prefix string) string {
	if prefix == "" {
		return "the file"
	}
	return strings.TrimSuffix(prefix, ".")
}
