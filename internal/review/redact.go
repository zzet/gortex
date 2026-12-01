package review

import "github.com/zzet/gortex/internal/secretredact"

// redactPlaceholder replaces a matched secret span in a comment body before the
// body ever leaves the machine. A reviewer can still tell a secret was present
// (the placeholder is visible) without the secret itself egressing.
const redactPlaceholder = secretredact.Placeholder

// RedactSecrets scrubs secrets out of text that is not source code — config
// files and other data — treating every assigned value as data. It withholds
// value-shaped credentials (AWS keys, GitHub / GitLab / OpenAI / Slack /
// Stripe / npm / SendGrid tokens, PEM and PGP private-key blocks, JWTs,
// Authorization headers), URL userinfo passwords and keys, and the values of
// credential-named keys. Every withheld span is replaced with «redacted»; the
// returned int is the number of spans. See package secretredact.
func RedactSecrets(body string) (string, int) {
	return secretredact.Secrets(body)
}

// RedactSecretsInCode is RedactSecrets for text that quotes source code
// (review comment bodies, source windows): an unquoted value that is a code
// expression is left readable, and ';' ends an unquoted value. Literals are
// redacted exactly as RedactSecrets does.
//
// It is the pre-egress gate for posted review comments: a finding body — LLM
// free text or a quoted source line — can carry an inline credential, and it
// must be gone before any payload is built or any request is sent.
func RedactSecretsInCode(body string) (string, int) {
	return secretredact.SecretsInCode(body)
}
