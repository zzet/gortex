package review

import "github.com/zzet/gortex/internal/secretredact"

// IsConfigLeafLanguage reports whether a detected parser language code denotes a
// configuration / data-leaf file — one whose literal values (yaml, toml, ini,
// dotenv, properties, hcl) routinely carry credentials.
func IsConfigLeafLanguage(lang string) bool {
	return secretredact.IsConfigLeafLanguage(lang)
}

// IsConfigLeafPath reports whether a path is a configuration / data-leaf file by
// extension or basename, including files named like credential stores (.env
// variants, key material, tool credential files, cloud-credential JSON).
func IsConfigLeafPath(path string) bool {
	return secretredact.IsConfigLeafPath(path)
}

// RedactConfigLeaf withholds secret-shaped values from a config-leaf file body
// while keeping benign keys and values readable, returning the redacted body and
// the count of values withheld. An obvious placeholder is left intact.
func RedactConfigLeaf(body string) (string, int) {
	return secretredact.Secrets(body)
}

// RedactConfigLeafFile is RedactConfigLeaf with the file's path, so formats
// that are not `key = value` are handled too (netrc, htpasswd, pgpass,
// Terraform state, PuTTY keys, unarmored key material, Kubernetes Secret data,
// values on the lines after a credential key).
func RedactConfigLeafFile(path, body string) (string, int) {
	return secretredact.ConfigLeaf(path, body)
}
