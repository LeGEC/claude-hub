package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/BurntSushi/toml"
)

// SystemConfig is the configuration file when the user has none. A var for
// the tests.
var SystemConfig = "/etc/claude-hub/claude-hub.toml"

// config is the configuration file: the token, and the hub options.
type config struct {
	path  string         // the file, or "" for none
	Token string         `toml:"token"`
	Hub   map[string]any `toml:"hub"` // by option name; "token" is the hub's own token
}

// userConfigPath is $XDG_CONFIG_HOME/claude-hub/claude-hub.toml (default
// ~/.config/claude-hub/claude-hub.toml), or "" without a home.
func userConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "claude-hub", "claude-hub.toml")
}

// configFlags are the options that choose the configuration file, in
// every command.
type configFlags struct {
	file *string
	none *bool
}

func addConfigFlags(fs *flag.FlagSet) configFlags {
	return configFlags{
		file: fs.String("config-file", "", "configuration file (default: $XDG_CONFIG_HOME/claude-hub/claude-hub.toml, else "+SystemConfig+")"),
		none: fs.Bool("no-config", false, "read no configuration file"),
	}
}

// load reads the configuration file: the one of --config-file, which must
// exist, else the first that exists of the user's and the system's. With
// --no-config, or with no file, the configuration is empty.
func (c configFlags) load() (*config, error) {
	if *c.none {
		if *c.file != "" {
			return nil, errors.New("--config-file and --no-config exclude each other")
		}
		return &config{}, nil
	}
	if *c.file != "" {
		return readConfig(*c.file)
	}
	for _, path := range []string{userConfigPath(), SystemConfig} {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			return readConfig(path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("configuration file: %w", err)
		}
	}
	return &config{}, nil
}

func readConfig(path string) (*config, error) {
	cfg := &config{path: path}
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, fmt.Errorf("configuration file %s: %w", path, err)
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		return nil, fmt.Errorf("configuration file %s: unknown key %s (want token and [hub])", path, extra[0])
	}
	return cfg, nil
}

// token is the token of a command: CLAUDE_HUB_TOKEN, else the one of the
// file, else "".
func (c *config) token() string {
	if t := os.Getenv("CLAUDE_HUB_TOKEN"); t != "" {
		return t
	}
	return c.Token
}

// hubToken is the token of the hub: CLAUDE_HUB_TOKEN, else the token of
// [hub], else the one of the file, else "".
func (c *config) hubToken() (string, error) {
	if t := os.Getenv("CLAUDE_HUB_TOKEN"); t != "" {
		return t, nil
	}
	if v, ok := c.Hub["token"]; ok {
		t, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("configuration file %s: [hub] token: want a string", c.path)
		}
		return t, nil
	}
	return c.Token, nil
}

// apply gives the options of the section (as [hub]) to fs, after
// fs.Parse: an option of the command line wins over the file, but a
// repeatable one (as --agents) adds to the values of the file, which come
// first. skip are keys of the section that are not options.
func (c *config) apply(fs *flag.FlagSet, section string, values map[string]any, skip ...string) error {
	onLine := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { onLine[f.Name] = true })
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names) // the first error is the same at each run
	for _, name := range names {
		if slices.Contains(skip, name) {
			continue
		}
		bad := func(format string, a ...any) error {
			return fmt.Errorf("configuration file %s: [%s] %s: %s", c.path, section, name, fmt.Sprintf(format, a...))
		}
		f := fs.Lookup(name)
		if f == nil || name == "config-file" || name == "no-config" || name == "check" {
			return bad("unknown option")
		}
		vals, err := scalars(values[name])
		if err != nil {
			return bad("%v", err)
		}
		if m, ok := f.Value.(*multiFlag); ok {
			*m = append(vals, *m...)
			continue
		}
		if len(vals) != 1 {
			return bad("want one value, not a list")
		}
		if onLine[name] {
			continue
		}
		if err := f.Value.Set(vals[0]); err != nil {
			return bad("%v", err)
		}
	}
	return nil
}

// scalars returns a TOML value as option values: one for a scalar, one for
// each element of an array.
func scalars(v any) ([]string, error) {
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		switch e := e.(type) {
		case string, bool, int64, float64:
			out = append(out, fmt.Sprint(e))
		default:
			return nil, fmt.Errorf("want a string, a number, a boolean or a list of them, not %T", e)
		}
	}
	return out, nil
}
