package web

import "regexp"

var reAxcVersion = regexp.MustCompile(`(?m)^VERSION="([^"]+)"`)

// AxcVersion — версия клиента axc, которую раздаёт сервис (/axc): по ней клиент понимает, что устарел.
func AxcVersion() string {
	b, err := assets.ReadFile("static/axc")
	if err != nil {
		return ""
	}
	if m := reAxcVersion.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}
