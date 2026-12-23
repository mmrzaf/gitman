package web

import "strings"

// deviceName turns a user agent into what a person recognizes, such as
// "Firefox on Linux". An agent it does not know keeps its product name.
func deviceName(agent string) string {
	browser := firstMatch(agent, [][2]string{
		// Browsers built on Chromium name Chrome as well, and Chrome names
		// Safari, so the specific ones come first.
		{"Edg", "Edge"}, {"OPR/", "Opera"}, {"SamsungBrowser/", "Samsung Internet"},
		{"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"},
		{"Chrome/", "Chrome"}, {"CriOS/", "Chrome"},
		{"Safari/", "Safari"},
	})
	if browser == "" {
		browser, _, _ = strings.Cut(agent, " ")
		browser, _, _ = strings.Cut(browser, "/")
		if browser == "" {
			return "Unknown device"
		}
	}
	system := firstMatch(agent, [][2]string{
		// Android names Linux, and an iPhone names Mac OS X.
		{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"CrOS", "ChromeOS"}, {"Windows", "Windows"}, {"Mac OS X", "macOS"}, {"Linux", "Linux"},
	})
	if system == "" {
		return browser
	}
	return browser + " on " + system
}

func firstMatch(s string, names [][2]string) string {
	for _, name := range names {
		if strings.Contains(s, name[0]) {
			return name[1]
		}
	}
	return ""
}
