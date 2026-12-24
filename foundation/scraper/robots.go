package scraper

import (
	"bufio"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// robotsRules is the robots.txt group that applies to one user agent.
type robotsRules struct {
	rules      []robotsRule
	crawlDelay time.Duration
}

type robotsRule struct {
	allow   bool
	length  int // length of the path pattern; the longest match wins
	pattern *regexp.Regexp
}

// parseRobots returns the rules that apply to userAgent: those of the most
// specific group naming it, or those of the "*" group.
func parseRobots(body, userAgent string) robotsRules {
	ua := strings.ToLower(userAgent)
	groups := make(map[string]*robotsRules)
	var current []string // agents named by the group being read
	inRules := false

	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)

		if key == "user-agent" {
			if inRules {
				current, inRules = nil, false
			}
			agent := strings.ToLower(value)
			current = append(current, agent)
			if groups[agent] == nil {
				groups[agent] = &robotsRules{}
			}
			continue
		}

		switch key {
		case "allow", "disallow":
			inRules = true
			if value == "" {
				continue // "Disallow:" with no path allows everything
			}
			rule := robotsRule{allow: key == "allow", length: len(value), pattern: robotsPattern(value)}
			for _, agent := range current {
				groups[agent].rules = append(groups[agent].rules, rule)
			}
		case "crawl-delay":
			inRules = true
			secs, err := strconv.ParseFloat(value, 64)
			if err != nil || secs < 0 {
				continue
			}
			for _, agent := range current {
				groups[agent].crawlDelay = time.Duration(secs * float64(time.Second))
			}
		}
	}

	best := ""
	for agent := range groups {
		if agent != "*" && agent != "" && strings.Contains(ua, agent) && len(agent) > len(best) {
			best = agent
		}
	}
	if best == "" {
		best = "*"
	}
	if g := groups[best]; g != nil {
		return *g
	}
	return robotsRules{}
}

// robotsPattern compiles a robots.txt path, where "*" matches any run of
// characters and a trailing "$" anchors the end.
func robotsPattern(path string) *regexp.Regexp {
	anchored := strings.HasSuffix(path, "$")
	path = strings.TrimSuffix(path, "$")
	expr := "^" + strings.ReplaceAll(regexp.QuoteMeta(path), `\*`, ".*")
	if anchored {
		expr += "$"
	}
	return regexp.MustCompile(expr)
}

// allowed reports whether a path (with its query) may be fetched. The longest
// matching rule wins, and an allow rule wins a tie.
func (r robotsRules) allowed(path string) bool {
	allow, length := true, -1
	for _, rule := range r.rules {
		if !rule.pattern.MatchString(path) {
			continue
		}
		if rule.length > length || (rule.length == length && rule.allow) {
			allow, length = rule.allow, rule.length
		}
	}
	return allow
}
