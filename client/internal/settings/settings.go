// Package settings loads optional client configuration before command dispatch.
package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sh/tacit/client/internal/modelrun"

	"go.yaml.in/yaml/v3"
)

type Models struct {
	Curate   string `yaml:"curate"`
	Judge    string `yaml:"judge"`
	Dream    string `yaml:"dream"`
	Verify   string `yaml:"verify"`
	Fallback string `yaml:"verify_fallback"`
	Review   string `yaml:"review"`
}

type Runners struct {
	Dream  string `yaml:"dream"`
	Curate string `yaml:"curate"`
	Judge  string `yaml:"judge"`
	Verify string `yaml:"verify"`
	Review string `yaml:"review"`
}

type Utility struct {
	Provider  string   `yaml:"provider"`
	Model     string   `yaml:"model"`
	Endpoint  string   `yaml:"endpoint"`
	Region    string   `yaml:"region"`
	Threshold *float64 `yaml:"threshold"`
	Timeout   string   `yaml:"timeout"`
	KeyFile   string   `yaml:"key_file"`
	AuditDir  string   `yaml:"audit_dir"`
}

// Gate is the relevance gate on the prompt block (SPEC.md, "The relevance
// gate"): a model that scores each line for the request; off without a
// provider.
type Gate struct {
	Provider  string         `yaml:"provider"` // bedrock or openai
	Model     string         `yaml:"model"`
	Endpoint  string         `yaml:"endpoint"` // openai: the base URL
	Region    string         `yaml:"region"`   // bedrock
	Threshold *float64       `yaml:"threshold"`
	Timeout   string         `yaml:"timeout"`
	KeyFile   string         `yaml:"key_file"`
	Fields    map[string]any `yaml:"fields"` // extra request fields the model takes
}

// Delivery switches and bounds the hooks' repo-first delivery (SPEC.md,
// Delivery). Each switch is on or off; every one defaults to on.
type Delivery struct {
	RepoStart      string   `yaml:"repo_start"`      // TACIT_DELIVERY_REPO_START
	RepoAliases    string   `yaml:"repo_aliases"`    // TACIT_DELIVERY_REPO_ALIASES
	PromptMetadata string   `yaml:"prompt_metadata"` // TACIT_DELIVERY_PROMPT_METADATA
	PromptAction   string   `yaml:"prompt_action"`   // TACIT_DELIVERY_PROMPT_ACTION
	Instruction    string   `yaml:"instruction"`     // TACIT_DELIVERY_INSTRUCTION
	ToolPush       string   `yaml:"tool_push"`       // TACIT_DELIVERY_TOOL_PUSH: no effect since the PreToolUse push ended; read so older files load
	PushCommands   string   `yaml:"push_commands"`   // TACIT_DELIVERY_PUSH_COMMANDS: no effect since the PreToolUse push ended; read so older files load
	Dedup          string   `yaml:"dedup"`           // TACIT_DELIVERY_DEDUP: hold facts the instruction files already hold, on by default
	DedupFiles     string   `yaml:"dedup_files"`     // TACIT_DELIVERY_DEDUP_FILES: colon-separated instruction files a session already carries, beyond its repositories' AGENTS.md
	TreePointer    string   `yaml:"tree_pointer"`    // TACIT_DELIVERY_TREE_POINTER
	StartCeiling   *int     `yaml:"start_ceiling"`   // TACIT_DELIVERY_START_CEILING
	PromptCeiling  *int     `yaml:"prompt_ceiling"`  // TACIT_DELIVERY_PROMPT_CEILING
	PromptRelative *float64 `yaml:"prompt_relative"` // TACIT_DELIVERY_PROMPT_RELATIVE
	MetaCeiling    *int     `yaml:"meta_ceiling"`    // TACIT_DELIVERY_META_CEILING
	Log            string   `yaml:"log"`             // TACIT_DELIVERY_LOG: the private delivery log (SPEC.md, "Delivery log")
	Titles         string   `yaml:"titles"`          // TACIT_DELIVERY_TITLES: hook lines as titles, on by default (SPEC.md, "Titles")
	LogDays        *int     `yaml:"log_days"`        // TACIT_DELIVERY_LOG_DAYS
}

type Config struct {
	Utility         Utility  `yaml:"utility"`
	Gate            Gate     `yaml:"gate"`
	Delivery        Delivery `yaml:"delivery"`
	DreamMaxRuntime string   `yaml:"dream_max_runtime"`
	// DreamAgentWindows is what the dreamer does with a window that holds no
	// turn of the owner's (TACIT_DREAM_AGENT_WINDOWS): all (the default),
	// recent:<days> or none.
	DreamAgentWindows string `yaml:"dream_agent_windows"`
	// DreamHeldChars is the list of facts already held a dream window's
	// prompt carries (TACIT_DREAM_HELD_CHARS): off (the default), on, or a
	// size in characters.
	DreamHeldChars string `yaml:"dream_held_chars"`
	// StaleWorkers is how many facts the curator's stale step checks at once
	// (git commands in parallel); 0 is the default, 4.
	StaleWorkers int                        `yaml:"stale_workers"`
	Efforts      map[string]string          `yaml:"efforts"`
	Profiles     map[string]string          `yaml:"profiles"`
	Providers    map[string]string          `yaml:"providers"`
	Timeouts     map[string]string          `yaml:"timeouts"`
	Fallbacks    map[string]*modelrun.Route `yaml:"fallbacks"`
	RunnerArgs   map[string][]string        `yaml:"runner_args"`
	Runner       string                     `yaml:"runner"`
	Runners      Runners                    `yaml:"runners"`
	Commands     map[string]string          `yaml:"commands"`

	Store       string   `yaml:"store"`
	Projects    string   `yaml:"projects"`
	Index       string   `yaml:"index"`
	Keys        string   `yaml:"keys"`
	Local       string   `yaml:"local_overlay"`
	LocalLayer  string   `yaml:"local_layer"` // TACIT_LOCAL_LAYER, on or off (default): a read-only clone dreams and curates into its overlay
	OwnerNames  []string `yaml:"owner_names"`
	HermesDB    string   `yaml:"hermes_db"` // TACIT_HERMES_DB; "off" reads no Hermes store
	Reviewer    string   `yaml:"reviewer"`  // TACIT_REVIEWER, on (default) or off: the reviewer judges agents' notes against their sessions (SPEC.md, "The reviewer")
	MemoryMD    string   `yaml:"memory_md"` // TACIT_MEMORY_MD, on (default) or off: a bridge for older clients, to be dropped (index.On)
	VerifyRoots []string `yaml:"verify_roots"`
	Models      Models   `yaml:"models"`
}

// agentWindowsRx is the form of dream_agent_windows; dream.ParseAgentWindows
// checks the bound on the days.
var agentWindowsRx = regexp.MustCompile(`^(?:all|none|recent:([1-9][0-9]{0,3}))$`)

func Path() string {
	if p := os.Getenv("TACIT_SETTINGS"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		if d, err := os.UserConfigDir(); err == nil {
			return filepath.Join(d, "tacit", "config.yaml")
		}
	}
	return filepath.Join(home, ".config", "tacit", "config.yaml")
}

// Load applies file values only where the environment has no override. Relative
// paths are resolved against the configuration file, not a hook's working dir.
func Load(path string, required bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	source := path
	if info.Mode()&os.ModeSymlink != 0 {
		source, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("read config %s: %w", path, err)
		}
	}
	b, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	var c Config
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&c); err == io.EOF {
		return nil
	} else if err != nil {
		return fmt.Errorf("invalid config %s: %w", path, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("config must contain one YAML document")
	}
	base, err := filepath.Abs(filepath.Dir(source))
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	resolve := func(p string) string {
		if p == "" {
			return ""
		}
		if p == "~" {
			return home
		}
		if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
			return filepath.Join(home, p[2:])
		}
		if !filepath.IsAbs(p) {
			return filepath.Join(base, p)
		}
		return filepath.Clean(p)
	}
	explicitEmpty := map[string]bool{}
	if c.StaleWorkers < 0 {
		return fmt.Errorf("stale_workers must be 0 (the default) or more")
	}
	if c.DreamMaxRuntime != "" {
		if limit, err := time.ParseDuration(c.DreamMaxRuntime); err != nil || limit < 0 {
			return fmt.Errorf("dream_max_runtime must be a nonnegative duration")
		}
	}
	if v := strings.ToLower(strings.TrimSpace(c.DreamAgentWindows)); v != "" {
		m := agentWindowsRx.FindStringSubmatch(v)
		ok := m != nil
		if ok && m[1] != "" {
			days, _ := strconv.Atoi(m[1])
			ok = days <= 3650
		}
		if !ok {
			return fmt.Errorf("dream_agent_windows must be all, none or recent:<days> (1 to 3650)")
		}
	}
	if v := strings.ToLower(strings.TrimSpace(c.DreamHeldChars)); v != "" && v != "on" && v != "off" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			return fmt.Errorf("dream_held_chars must be on, off or a number of characters")
		}
	}
	switch strings.ToLower(c.LocalLayer) {
	case "", "on", "off", "true", "false":
	default:
		return fmt.Errorf("local_layer must be on or off")
	}
	switch strings.ToLower(c.Reviewer) {
	case "", "on", "off":
	default:
		return fmt.Errorf("reviewer must be on or off")
	}
	switch strings.ToLower(c.MemoryMD) {
	case "", "on", "off", "true", "false":
	default:
		return fmt.Errorf("memory_md must be on or off")
	}
	for key, v := range map[string]string{"repo_start": c.Delivery.RepoStart, "repo_aliases": c.Delivery.RepoAliases, "prompt_metadata": c.Delivery.PromptMetadata, "prompt_action": c.Delivery.PromptAction, "instruction": c.Delivery.Instruction, "tool_push": c.Delivery.ToolPush, "push_commands": c.Delivery.PushCommands, "dedup": c.Delivery.Dedup, "tree_pointer": c.Delivery.TreePointer, "log": c.Delivery.Log, "titles": c.Delivery.Titles} {
		switch strings.ToLower(v) {
		case "", "on", "off", "true", "false":
		default:
			return fmt.Errorf("delivery.%s must be on or off", key)
		}
	}
	for key, v := range map[string]*int{"start_ceiling": c.Delivery.StartCeiling, "prompt_ceiling": c.Delivery.PromptCeiling, "meta_ceiling": c.Delivery.MetaCeiling} {
		if v != nil && (*v < 1 || *v > 20) {
			return fmt.Errorf("delivery.%s must be 1 to 20", key)
		}
	}
	if v := c.Delivery.PromptRelative; v != nil && (math.IsNaN(*v) || *v < 0 || *v > 1) {
		return fmt.Errorf("delivery.prompt_relative must be in [0,1]")
	}
	if v := c.Delivery.LogDays; v != nil && (*v < 1 || *v > 366) {
		return fmt.Errorf("delivery.log_days must be 1 to 366")
	}
	values := map[string]string{"TACIT_LOCAL_LAYER": strings.ToLower(c.LocalLayer), "TACIT_MEMORY_MD": strings.ToLower(c.MemoryMD), "TACIT_STORE": resolve(c.Store), "TACIT_PROJECTS": resolve(c.Projects), "TACIT_INDEX": resolve(c.Index), "TACIT_CONFIG": resolve(c.Keys), "TACIT_LOCAL": resolve(c.Local), "TACIT_OWNER_NAMES": strings.Join(c.OwnerNames, ","), "TACIT_CURATE_MODEL": c.Models.Curate, "TACIT_JUDGE_MODEL": c.Models.Judge, "TACIT_DREAM_MODEL": c.Models.Dream, "TACIT_VERIFY_MODEL": c.Models.Verify, "TACIT_VERIFY_FALLBACK_MODEL": c.Models.Fallback, "TACIT_REVIEW_MODEL": c.Models.Review, "TACIT_REVIEWER": strings.ToLower(c.Reviewer)}
	switch c.Utility.Provider {
	case "", "jev":
		if c.Utility.Model != "" || c.Utility.Endpoint != "" || c.Utility.Region != "" {
			return fmt.Errorf("utility provider jev is pinned: model, endpoint and region are not settable")
		}
	case "systemone":
		if c.Utility.Endpoint == "" {
			return fmt.Errorf("utility provider systemone needs endpoint")
		}
	case "openai":
		if c.Utility.Endpoint == "" || c.Utility.Model == "" {
			return fmt.Errorf("utility provider openai needs endpoint and model")
		}
	case "bedrock":
		if c.Utility.Model == "" {
			return fmt.Errorf("utility provider bedrock needs model")
		}
	default:
		return fmt.Errorf("utility provider must be jev, systemone, bedrock, openai or empty")
	}
	if c.Utility.Provider != "" && c.Utility.Provider != "jev" && c.Utility.Threshold == nil {
		return fmt.Errorf("utility provider %s needs a threshold: scores from different models are not on one scale", c.Utility.Provider)
	}
	if c.Utility.Threshold != nil {
		v := *c.Utility.Threshold
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			return fmt.Errorf("utility threshold must be in [0,1]")
		}
		values["TACIT_UTILITY_THRESHOLD"] = strconv.FormatFloat(v, 'g', -1, 64)
	}
	if c.Utility.Timeout != "" {
		v, err := time.ParseDuration(c.Utility.Timeout)
		if err != nil || v <= 0 || v > 2*time.Second {
			return fmt.Errorf("utility timeout must be positive and no more than 2s")
		}
	}
	switch c.Gate.Provider {
	case "":
	case "bedrock":
		if c.Gate.Model == "" {
			return fmt.Errorf("gate provider bedrock needs model")
		}
	case "openai":
		if c.Gate.Endpoint == "" || c.Gate.Model == "" {
			return fmt.Errorf("gate provider openai needs endpoint and model")
		}
	default:
		return fmt.Errorf("gate provider must be bedrock, openai or empty")
	}
	if c.Gate.Provider != "" {
		v := c.Gate.Threshold
		if v == nil || math.IsNaN(*v) || *v < 0 || *v > 1 {
			return fmt.Errorf("gate provider %s needs a threshold in [0,1]: scores from different models are not on one scale", c.Gate.Provider)
		}
		values["TACIT_GATE_THRESHOLD"] = strconv.FormatFloat(*v, 'g', -1, 64)
	}
	if c.Gate.Timeout != "" {
		v, err := time.ParseDuration(c.Gate.Timeout)
		if err != nil || v <= 0 || v > 2*time.Second {
			return fmt.Errorf("gate timeout must be positive and no more than 2s")
		}
	}
	if len(c.Gate.Fields) > 0 {
		b, err := json.Marshal(c.Gate.Fields)
		if err != nil {
			return fmt.Errorf("gate fields must be a map of JSON values: %v", err)
		}
		values["TACIT_GATE_FIELDS"] = string(b)
	}
	values["TACIT_GATE_PROVIDER"] = c.Gate.Provider
	values["TACIT_GATE_MODEL"] = c.Gate.Model
	values["TACIT_GATE_ENDPOINT"] = c.Gate.Endpoint
	values["TACIT_GATE_REGION"] = c.Gate.Region
	values["TACIT_GATE_TIMEOUT"] = c.Gate.Timeout
	values["TACIT_GATE_KEY_FILE"] = resolve(c.Gate.KeyFile)
	for key, v := range map[string]string{"REPO_START": c.Delivery.RepoStart, "REPO_ALIASES": c.Delivery.RepoAliases, "PROMPT_METADATA": c.Delivery.PromptMetadata, "PROMPT_ACTION": c.Delivery.PromptAction, "INSTRUCTION": c.Delivery.Instruction, "TOOL_PUSH": c.Delivery.ToolPush, "PUSH_COMMANDS": c.Delivery.PushCommands, "DEDUP": c.Delivery.Dedup, "TREE_POINTER": c.Delivery.TreePointer, "LOG": c.Delivery.Log, "TITLES": c.Delivery.Titles} {
		values["TACIT_DELIVERY_"+key] = strings.ToLower(v)
	}
	// dedup_files holds paths, not switches: it keeps its case.
	values["TACIT_DELIVERY_DEDUP_FILES"] = c.Delivery.DedupFiles
	for key, v := range map[string]*int{"START_CEILING": c.Delivery.StartCeiling, "PROMPT_CEILING": c.Delivery.PromptCeiling, "META_CEILING": c.Delivery.MetaCeiling, "LOG_DAYS": c.Delivery.LogDays} {
		if v != nil {
			values["TACIT_DELIVERY_"+key] = strconv.Itoa(*v)
		}
	}
	if v := c.Delivery.PromptRelative; v != nil {
		values["TACIT_DELIVERY_PROMPT_RELATIVE"] = strconv.FormatFloat(*v, 'g', -1, 64)
	}
	values["TACIT_UTILITY_PROVIDER"] = c.Utility.Provider
	values["TACIT_UTILITY_MODEL"] = c.Utility.Model
	values["TACIT_UTILITY_ENDPOINT"] = c.Utility.Endpoint
	values["TACIT_UTILITY_REGION"] = c.Utility.Region
	values["TACIT_UTILITY_TIMEOUT"] = c.Utility.Timeout
	values["TACIT_UTILITY_KEY_FILE"] = resolve(c.Utility.KeyFile)
	values["TACIT_UTILITY_AUDIT_DIR"] = resolve(c.Utility.AuditDir)
	values["TACIT_HERMES_DB"] = resolve(c.HermesDB)
	if strings.EqualFold(c.HermesDB, "off") {
		values["TACIT_HERMES_DB"] = "off"
	}
	values["TACIT_RUNNER"] = c.Runner
	values["TACIT_DREAM_MAX_RUNTIME"] = c.DreamMaxRuntime
	values["TACIT_DREAM_AGENT_WINDOWS"] = strings.ToLower(strings.TrimSpace(c.DreamAgentWindows))
	values["TACIT_DREAM_HELD_CHARS"] = strings.ToLower(strings.TrimSpace(c.DreamHeldChars))
	if c.StaleWorkers > 0 {
		values["TACIT_STALE_WORKERS"] = strconv.Itoa(c.StaleWorkers)
	}
	for role, name := range map[string]string{"DREAM": c.Runners.Dream, "CURATE": c.Runners.Curate, "JUDGE": c.Runners.Judge, "VERIFY": c.Runners.Verify, "REVIEW": c.Runners.Review} {
		values["TACIT_"+role+"_RUNNER"] = name
	}

	validRole := func(role string) bool {
		return role == "dream" || role == "curate" || role == "judge" || role == "verify" || role == "review"
	}
	for suffix, entries := range map[string]map[string]string{"EFFORT": c.Efforts, "PROFILE": c.Profiles, "PROVIDER": c.Providers, "TIMEOUT": c.Timeouts} {
		for role, value := range entries {
			if !validRole(role) {
				return fmt.Errorf("unknown job role %q", role)
			}
			if suffix == "TIMEOUT" {
				if d, err := time.ParseDuration(value); err != nil || d <= 0 {
					return fmt.Errorf("%s timeout must be a positive duration", role)
				}
			}
			key := "TACIT_" + strings.ToUpper(role) + "_" + suffix
			values[key] = value
			explicitEmpty[key] = suffix != "TIMEOUT"
		}
	}
	for role, route := range c.Fallbacks {
		if _, set := os.LookupEnv("TACIT_" + strings.ToUpper(role) + "_FALLBACK_MODEL"); set {
			continue
		}
		if !validRole(role) {
			return fmt.Errorf("unknown fallback role %q", role)
		}
		if route != nil {
			if err := modelrun.Validate(*route); err != nil {
				return fmt.Errorf("%s fallback: %w", role, err)
			}
		}
		b, _ := json.Marshal(route)
		values["TACIT_"+strings.ToUpper(role)+"_FALLBACK"] = string(b)
	}
	validRunner := func(name string) bool {
		switch name {
		case "", "claude", "codex", "hermes", "grok", "pi", "muse", "agy":
			return true
		}
		return false
	}
	for key, value := range values {
		if strings.HasSuffix(key, "_RUNNER") && !validRunner(value) {
			return fmt.Errorf("unknown runner %q in %s", value, key)
		}
	}
	for name, command := range c.Commands {
		if name == "" || !validRunner(name) {
			return fmt.Errorf("unknown runner command %q", name)
		}
		if strings.ContainsAny(command, "/\\") {
			command = resolve(command)
		}
		values["TACIT_"+strings.ToUpper(name)+"_COMMAND"] = command
	}
	for name, args := range c.RunnerArgs {
		if name == "" || !validRunner(name) {
			return fmt.Errorf("unknown runner arguments %q", name)
		}
		b, _ := json.Marshal(args)
		values["TACIT_"+strings.ToUpper(name)+"_ARGS"] = string(b)
	}
	var roots []string
	for _, p := range c.VerifyRoots {
		if p != "" {
			roots = append(roots, resolve(p))
		}
	}
	values["TACIT_VERIFY_ROOTS"] = strings.Join(roots, string(filepath.ListSeparator))
	for key, value := range values {
		if _, set := os.LookupEnv(key); !set && (value != "" || explicitEmpty[key]) {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}
