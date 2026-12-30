package astquery

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Each rule must stay silent on the form its description recommends, and keep
// firing on the unsafe form and on values it cannot judge.
func TestSASTRulesSkipSafeForms(t *testing.T) {
	java := func(body string) string {
		return "class T implements X509TrustManager {\n  public void checkServerTrusted(X509Certificate[] chain, String a) throws CertificateException {" + body + "}\n}"
	}
	tests := []struct {
		rule, lang, file string
		safe, unsafe     []string
	}{
		{"php-curl-no-verify", "php", "a.php", []string{
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, true);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, TRUE);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, 1);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYHOST, 2);`,
		}, []string{
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, false);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, 0);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYPEER, $verify);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYHOST, 0);`,
			`<?php curl_setopt($ch, CURLOPT_SSL_VERIFYHOST, 1);`,
		}},
		{"py-yaml-load-unsafe", "python", "a.py", []string{
			`yaml.load(d, Loader=yaml.SafeLoader)`,
			`yaml.load(d, yaml.CSafeLoader)`,
			`yaml.load(Loader=SafeLoader, stream=d)`,
			`yaml.load(d, Loader=yaml.BaseLoader)`,
		}, []string{
			`yaml.load(d)`,
			`yaml.load(d, Loader=yaml.Loader)`,
			`yaml.load(d, Loader=yaml.UnsafeLoader)`,
			`yaml.load(d, yaml.FullLoader)`,
			`yaml.load(d, Loader=loader)`,
			`yaml.load(d, Loader=mine.SafeLoader)`,
			`yaml.load(SafeLoader)`,
		}},
		{"js-target-blank-no-noopener", "javascript", "a.jsx", []string{
			`const a = <a href={u} target="_blank" rel="noopener noreferrer">x</a>;`,
			`const a = <a rel="nofollow noreferrer" target="_blank">x</a>;`,
			`const a = <Link target="_blank" rel={"noopener"} />;`,
		}, []string{
			`const a = <a href={u} target="_blank">x</a>;`,
			`const a = <a target="_blank" rel="nofollow">x</a>;`,
			`const a = <p rel="noopener"><a target="_blank">x</a></p>;`,
			`const a = <a target="_blank" title="rel=noopener">x</a>;`,
		}},
		{"js-target-blank-no-noopener", "tsx", "a.tsx", []string{
			`const a = <a target="_blank" rel="noopener">x</a>;`,
		}, []string{
			`const a = <a target="_blank">x</a>;`,
		}},
		{"ruby-open3-with-string", "ruby", "a.rb", []string{
			`Open3.capture3('ls', dir)`,
			`Open3.capture3 'ls', dir`,
			`Open3.capture3({ 'A' => '1' }, 'ls', dir, chdir: '/')`,
			`Open3.popen3(*cmd) { |i, o, e, t| o.read }`,
			`Open3.popen3(['ls', 'ls'])`,
			`Open3.popen3(environment, ['ls', 'ls'])`,
			`Open3.capture3(environment, 'ls', dir)`,
			`Open3.capture3("#{bin}/ls", dir)`,
		}, []string{
			`Open3.capture3("ls #{dir}")`,
			`Open3.capture3("ls #{dir}", stdin_data: "x")`,
			`Open3.capture3({ 'A' => '1' }, "ls #{dir}")`,
			`Open3.capture3(env, "ls #{dir}")`,
			`Open3.capture3(environment, "ls #{dir}")`,
			`Open3.capture3(opts[:env], "ls #{dir}")`,
			`Open3.capture3(cmd, dir)`,
			`Open3.popen3(cmd) { |i, o, e, t| o.read }`,
		}},
		{"java-trust-all-certs", "java", "T.java", []string{
			java(` if (chain.length == 0) { throw new CertificateException("empty"); } `),
			java(` delegate.checkServerTrusted(chain, a); `),
			java(` chain[0].checkValidity(); `),
			java(` chain[0].verify(caKey); `),
			java(` validateCertChain(chain); `),
		}, []string{
			java(``),
			java(` return; `),
			java(` /* throw */ `),
			java(` log.info("trusted"); `),
			java(` Preconditions.checkNotNull(chain); `),
			java(` checkArgument(chain.length > 0); `),
			java(` trustAllCerts(chain); `),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.rule+"/"+tt.lang, func(t *testing.T) {
			for _, src := range tt.safe {
				require.Equal(t, 0, runDetector(t, tt.rule, tt.lang, tt.file, src).Total, "safe:\n%s", src)
			}
			for _, src := range tt.unsafe {
				require.Equal(t, 1, runDetector(t, tt.rule, tt.lang, tt.file, src).Total, "unsafe:\n%s", src)
			}
		})
	}
}
