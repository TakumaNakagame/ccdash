package fileview

import (
	"path"
	"strings"
)

// deniedDirs are directory names whose contents are never shown, wherever
// they sit under the root: version-control internals and credential
// stores.
var deniedDirs = map[string]bool{
	".git": true, ".ssh": true, ".aws": true, ".gnupg": true, ".claude-ent": true,
	".kube": true, ".docker": true, ".terraform": true, ".password-store": true,
	".azure": true, ".oci": true,
}

// deniedPairs are "<dir>/<name>" pairs denied as a whole directory.
var deniedPairs = map[string]bool{
	".config/gcloud": true, ".config/gh": true, ".config/op": true,
}

// deniedNames are file names (lower case) never shown.
var deniedNames = map[string]bool{
	".netrc": true, "_netrc": true, ".npmrc": true, ".pypirc": true, ".pgpass": true, ".git-credentials": true,
	".htpasswd": true, "known_hosts": true, "authorized_keys": true, ".boto": true, ".s3cfg": true,
	".vault-token": true, ".dockercfg": true,
}

// deniedExts are extensions (lower case) never shown.
var deniedExts = map[string]bool{
	".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true, ".kdbx": true,
	".tfvars": true, ".ppk": true, ".asc": true, ".gpg": true, ".age": true,
}

// envOK are .env-style names that only hold examples.
var envOK = map[string]bool{
	".env.example": true, ".env.sample": true, ".env.template": true, ".env.dist": true, ".env.defaults": true,
}

// Denied says why rel (slash-separated, relative to a root) is never shown,
// or "" when it may be. It looks at every component, so a file inside a
// denied directory is denied too.
func Denied(rel string) string {
	if rel == "" {
		return ""
	}
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		lp := strings.ToLower(p)
		if deniedDirs[lp] {
			return "secret store: " + p
		}
		if i > 0 && deniedPairs[strings.ToLower(parts[i-1])+"/"+lp] {
			return "secret store: " + parts[i-1] + "/" + p
		}
	}
	name := strings.ToLower(parts[len(parts)-1])
	dir := ""
	if len(parts) > 1 {
		dir = strings.ToLower(parts[len(parts)-2])
	}
	switch {
	case deniedNames[name]:
		return "credentials file"
	case deniedExts[path.Ext(name)]:
		return "key or secret file"
	case (name == ".env" || strings.HasPrefix(name, ".env.") || strings.HasSuffix(name, ".env")) && !envOK[name]:
		return "environment file"
	case strings.HasPrefix(name, "id_rsa"), strings.HasPrefix(name, "id_dsa"), strings.HasPrefix(name, "id_ecdsa"), strings.HasPrefix(name, "id_ed25519"):
		return "ssh key"
	case strings.HasPrefix(name, "credentials"), strings.HasPrefix(name, "secrets."), name == "secrets":
		return "credentials file"
	case strings.Contains(name, "kubeconfig"):
		return "kubeconfig"
	case strings.Contains(name, ".tfstate"):
		return "terraform state"
	case name == "service-account.json", strings.HasSuffix(name, "-sa.json"), strings.HasSuffix(name, "-credentials.json"):
		return "credentials file"
	case dir == ".claude" && (name == "settings.local.json" || strings.Contains(name, ".local.")):
		return "local Claude settings"
	}
	return ""
}
