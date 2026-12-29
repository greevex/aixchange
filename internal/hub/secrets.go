package hub

import "regexp"

// Сканер секретов — распространённые семейства ключей, плюс JWT и свои: токен устройства
// или бота и одноразовая ссылка входа на сайт (по ней входят в чужой аккаунт — в письме ей не место).
var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"AWS access key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"GitHub token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}`)},
	// префиксы — https://docs.gitlab.com/security/tokens/#token-prefixes; GR1348941 — регистрация раннера
	{"GitLab token", regexp.MustCompile(`\bgl(?:pat|oas|dt|rtr?|cbt|jsrt|ptt|ft|imt|agent|wt|soat|ffct|hcat)-[A-Za-z0-9_-]{20,}|\bGR1348941[A-Za-z0-9_-]{20,}`)},
	{"Google API key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`)},
	{"Slack token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"OpenAI/Anthropic key", regexp.MustCompile(`sk-(?:ant-)?[A-Za-z0-9_-]{20,}`)},
	{"private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY`)},
	{"JWT", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"aixchange token", regexp.MustCompile(`ax[db]_[a-z2-7]{30,}`)},
	{"aixchange login link", regexp.MustCompile(`/login/k/[a-z2-7]{30,}`)},
}

// ScanSecrets возвращает имя первого найденного семейства секретов или "".
func ScanSecrets(body string) string {
	for _, p := range secretPatterns {
		if p.re.MatchString(body) {
			return p.name
		}
	}
	return ""
}
