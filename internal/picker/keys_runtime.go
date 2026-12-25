package picker

import (
	"crypto/sha256"
	"os"
	"strings"
	"sync"

	"github.com/Audacity88/eyrie-router/internal/config"
)

var runtimeKeys struct {
	sync.Mutex
	vault       *config.KeyVault
	revision    uint64
	environment [32]byte
	engine      *Engine
}

// RuntimeEngine checks the vault revision on each request and rebuilds provider
// clients after a successful save or delete. It uses the dashboard's vault,
// not a startup singleton. Unchanged credentials retain the engine's caches.
// Published engines are never mutated, so in-flight calls keep their clients.
func RuntimeEngine(vault *config.KeyVault) (*Engine, error) {
	if vault == nil {
		vault = config.GetKeyVault()
	}
	runtimeKeys.Lock()
	defer runtimeKeys.Unlock()
	revision := vault.Revision()
	environment := runtimeKeyEnvironment()
	if runtimeKeys.engine != nil && runtimeKeys.vault == vault && runtimeKeys.revision == revision && runtimeKeys.environment == environment {
		return runtimeKeys.engine, nil
	}
	engine, err := NewEngine(vault)
	if err != nil {
		return nil, err
	}
	runtimeKeys.vault, runtimeKeys.revision = vault, revision
	runtimeKeys.environment, runtimeKeys.engine = environment, engine
	return engine, nil
}

// Include environment overrides and paths so an environment-supplied key or
// provider setting never leaves a cached client using the previous value.
func runtimeKeyEnvironment() [32]byte {
	h := sha256.New()
	for _, name := range []string{
		"OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "EYRIE_PICKER_API_KEY", "EYRIE_PICKER_BASE_URL",
		"EYRIE_COMMANDER_PROVIDER", "EYRIE_PICKER_MODEL", "EYRIE_PICKER_REASONING", "EYRIE_PICKER_JSON_MODE",
		"EYRIE_PICKER_FAST_SCORER_URL", "EYRIE_PICKER_FAST_SCORER_KEY", "EYRIE_PICKER_USAGE_HOST", "EYRIE_PICKER_USAGE_KEY",
		"HOME", "EYRIE_PICKER_DATA", "EYRIE_PICKER_OBSERVATIONS",
	} {
		h.Write([]byte(os.Getenv(name)))
		h.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// ConfigurationHint is safe for API responses and commander tool results.
func ConfigurationHint() string {
	return strings.Replace(RankerSetupHint(), "No ranking model is set up:", "Model Picker not configured:", 1)
}
