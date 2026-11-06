// Package azure holds an Azure OpenAI account's settings. NeoPi reads them
// from the environment (AZURE_OPENAI_API_KEY, AZURE_OPENAI_API_VERSION,
// AZURE_OPENAI_DEPLOYMENT_NAME_MAP), one configuration per process; NeoProxy
// keeps them per account so a pool can hold several resources. The account's
// endpoint is its base URL; the key, API version and deployment map ride in
// the stored credential.
package azure

import (
	"encoding/json"
	"strings"
)

// Provider is NeoPi's provider id, and the name of an Azure account's
// openai-compatibility entry (a second endpoint takes a numeric suffix).
const Provider = "azure"

// Credential is an Azure account's key and request settings. Deployments is
// in AZURE_OPENAI_DEPLOYMENT_NAME_MAP's form: "model=deployment,…".
type Credential struct {
	APIKey      string `json:"apiKey"`
	APIVersion  string `json:"apiVersion,omitempty"`
	Deployments string `json:"deployments,omitempty"`
}

// ParseCredential reads a stored credential: the structured form, or a plain
// key with the default API version and no deployment map. ok is false for an
// empty or malformed value.
func ParseCredential(value string) (Credential, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return Credential{}, false
	}
	if !strings.HasPrefix(trimmed, "{") {
		return Credential{APIKey: trimmed}, true
	}
	var credential Credential
	if json.Unmarshal([]byte(trimmed), &credential) != nil {
		return Credential{}, false
	}
	credential.APIKey = strings.TrimSpace(credential.APIKey)
	credential.APIVersion = strings.TrimSpace(credential.APIVersion)
	credential.Deployments = strings.TrimSpace(credential.Deployments)
	if credential.APIKey == "" {
		return Credential{}, false
	}
	return credential, true
}

// Serialize stores a credential: a plain key when it carries no settings,
// so the stored value stays the key NeoPi would read.
func Serialize(credential Credential) string {
	if credential.APIVersion == "" && credential.Deployments == "" {
		return credential.APIKey
	}
	encoded, _ := json.Marshal(credential)
	return string(encoded)
}

// IsCompatName reports whether an openai-compatibility entry name is an
// Azure account's: "azure", or "azure-N" for a further endpoint.
func IsCompatName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == Provider {
		return true
	}
	suffix, ok := strings.CutPrefix(name, Provider+"-")
	if !ok || suffix == "" || suffix == "1" || suffix[0] == '0' {
		return false
	}
	return strings.Trim(suffix, "0123456789") == ""
}
