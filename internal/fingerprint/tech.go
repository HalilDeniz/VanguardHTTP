package fingerprint

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"vanguard-http/internal/models"
)

//go:embed rules/fingerprints.json
var embeddedFingerprintsJSON []byte

// TechEvidence carries all collected HTTP, HTML, DNS, TLS, and Favicon signals for a target.
type TechEvidence struct {
	URL         string
	Headers     http.Header
	Body        string
	CNAMEs      []string
	CertIssuer  string
	FaviconMMH3 *int32
}

type ruleSetFile struct {
	Version       string        `json:"version"`
	SchemaVersion int           `json:"schemaVersion"`
	Technologies  []rawTechRule `json:"technologies"`
}

type rawTechRule struct {
	Name        string            `json:"name"`
	Category    string            `json:"category"`
	Description string            `json:"description"`
	Website     string            `json:"website"`
	CPE         string            `json:"cpe"`
	Confidence  int               `json:"confidence"`
	Headers     map[string]string `json:"headers"`
	Cookies     []string          `json:"cookies"`
	CertIssuer  string            `json:"certIssuer"`
	DNS         *rawDNSRule       `json:"dns"`
	HTML        []string          `json:"html"`
	Scripts     []string          `json:"scripts"`
	Meta        map[string]string `json:"meta"`
	JS          []string          `json:"js"`
	URL         []string          `json:"url"`
	Icon        []string          `json:"icon"`
	Version     string            `json:"version"`
	Implies     []string          `json:"implies"`
	Excludes    []string          `json:"excludes"`
}

type rawDNSRule struct {
	CNAME []string `json:"cname"`
}

type compiledTechRule struct {
	name           string
	category       string
	baseConfidence int
	headers        map[string]*regexp.Regexp
	cookies        []string
	certIssuer     *regexp.Regexp
	cnamePatterns  []*regexp.Regexp
	htmlPatterns   []*regexp.Regexp
	scriptPatterns []*regexp.Regexp
	metaPatterns   map[string]*regexp.Regexp
	jsPatterns     []*regexp.Regexp
	urlPatterns    []*regexp.Regexp
	iconHashes     map[int32]struct{}
	versionRegex   *regexp.Regexp
	implies        []string
	excludes       []string
}

var (
	compiledRulesOnce sync.Once
	compiledRules     []compiledTechRule
	ruleIndexByName   map[string]compiledTechRule

	scriptSrcRegex = regexp.MustCompile(`(?is)<script[^>]+src\s*=\s*["']([^"']+)["']`)
	metaTagRegex   = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	metaNameRegex  = regexp.MustCompile(`(?i)\b(?:name|property)\s*=\s*["']([^"']+)["']`)
	metaContRegex  = regexp.MustCompile(`(?i)\bcontent\s*=\s*["']([^"']*)["']`)
)

func loadCompiledRules() {
	compiledRulesOnce.Do(func() {
		var parsed ruleSetFile
		if err := json.Unmarshal(embeddedFingerprintsJSON, &parsed); err != nil {
			return
		}

		compiledRules = make([]compiledTechRule, 0, len(parsed.Technologies))
		ruleIndexByName = make(map[string]compiledTechRule, len(parsed.Technologies))

		for _, raw := range parsed.Technologies {
			if strings.TrimSpace(raw.Name) == "" {
				continue
			}

			baseConf := raw.Confidence
			if baseConf <= 0 {
				baseConf = 85
			}

			cr := compiledTechRule{
				name:           raw.Name,
				category:       raw.Category,
				baseConfidence: baseConf,
				headers:        make(map[string]*regexp.Regexp, len(raw.Headers)),
				cookies:        raw.Cookies,
				metaPatterns:   make(map[string]*regexp.Regexp, len(raw.Meta)),
				iconHashes:     make(map[int32]struct{}, len(raw.Icon)),
				implies:        raw.Implies,
				excludes:       raw.Excludes,
			}

			for hdrName, pat := range raw.Headers {
				if re, err := regexp.Compile(pat); err == nil {
					cr.headers[strings.ToLower(strings.TrimSpace(hdrName))] = re
				}
			}

			if raw.CertIssuer != "" {
				if re, err := regexp.Compile(raw.CertIssuer); err == nil {
					cr.certIssuer = re
				}
			}

			if raw.DNS != nil {
				for _, pat := range raw.DNS.CNAME {
					if re, err := regexp.Compile("(?i)" + pat); err == nil {
						cr.cnamePatterns = append(cr.cnamePatterns, re)
					}
				}
			}

			for _, pat := range raw.HTML {
				if re, err := regexp.Compile("(?is)" + pat); err == nil {
					cr.htmlPatterns = append(cr.htmlPatterns, re)
				}
			}

			for _, pat := range raw.Scripts {
				if re, err := regexp.Compile("(?i)" + pat); err == nil {
					cr.scriptPatterns = append(cr.scriptPatterns, re)
				}
			}

			for metaKey, pat := range raw.Meta {
				if re, err := regexp.Compile(pat); err == nil {
					cr.metaPatterns[strings.ToLower(strings.TrimSpace(metaKey))] = re
				}
			}

			for _, pat := range raw.JS {
				if re, err := regexp.Compile(pat); err == nil {
					cr.jsPatterns = append(cr.jsPatterns, re)
				}
			}

			for _, pat := range raw.URL {
				if re, err := regexp.Compile("(?i)" + pat); err == nil {
					cr.urlPatterns = append(cr.urlPatterns, re)
				}
			}

			for _, iconStr := range raw.Icon {
				if val, err := strconv.ParseInt(strings.TrimSpace(iconStr), 10, 32); err == nil {
					cr.iconHashes[int32(val)] = struct{}{}
				}
			}

			if raw.Version != "" {
				if re, err := regexp.Compile(raw.Version); err == nil {
					cr.versionRegex = re
				}
			}

			compiledRules = append(compiledRules, cr)
			ruleIndexByName[strings.ToLower(cr.name)] = cr
		}
	})
}

// DetectTechnologies evaluates all v2.0 fingerprint signatures against collected probe evidence.
func DetectTechnologies(ev TechEvidence) []models.TechMatch {
	loadCompiledRules()
	if len(compiledRules) == 0 {
		return nil
	}

	cookieNames := extractCookieNames(ev.Headers)
	scriptURLs := extractScriptSources(ev.Body)
	metaTags := extractMetaTags(ev.Body)

	matchedMap := make(map[string]models.TechMatch)
	excludedSet := make(map[string]struct{})

	for i := range compiledRules {
		rule := &compiledRules[i]
		signals := 0
		detectedVersion := ""

		// 1. HTTP Response Headers
		for hdrKey, re := range rule.headers {
			vals := getHeaderValuesCaseInsensitive(ev.Headers, hdrKey)
			for _, v := range vals {
				if sub := re.FindStringSubmatch(v); sub != nil {
					signals++
					if detectedVersion == "" {
						detectedVersion = extractCapturedVersion(sub, v, rule.versionRegex)
					}
					break
				}
			}
		}

		// 2. Response Cookies (Set-Cookie names)
		if len(rule.cookies) > 0 && len(cookieNames) > 0 {
			for _, expectedCookie := range rule.cookies {
				expLower := strings.ToLower(expectedCookie)
				for actualCookie := range cookieNames {
					if actualCookie == expLower || strings.HasPrefix(actualCookie, expLower) {
						signals++
						break
					}
				}
			}
		}

		// 3. TLS Certificate Issuer
		if rule.certIssuer != nil && ev.CertIssuer != "" {
			if rule.certIssuer.MatchString(ev.CertIssuer) {
				signals++
			}
		}

		// 4. DNS CNAME Records
		if len(rule.cnamePatterns) > 0 && len(ev.CNAMEs) > 0 {
			for _, re := range rule.cnamePatterns {
				matchedCNAME := false
				for _, cname := range ev.CNAMEs {
					if re.MatchString(cname) {
						signals++
						matchedCNAME = true
						break
					}
				}
				if matchedCNAME {
					break
				}
			}
		}

		// 5. HTML Body Patterns
		if len(rule.htmlPatterns) > 0 && ev.Body != "" {
			for _, re := range rule.htmlPatterns {
				if sub := re.FindStringSubmatch(ev.Body); sub != nil {
					signals++
					if detectedVersion == "" {
						detectedVersion = extractCapturedVersion(sub, sub[0], rule.versionRegex)
					}
					break
				}
			}
		}

		// 6. External Script Sources (<script src="...">)
		if len(rule.scriptPatterns) > 0 && len(scriptURLs) > 0 {
			for _, re := range rule.scriptPatterns {
				matchedScript := false
				for _, src := range scriptURLs {
					if sub := re.FindStringSubmatch(src); sub != nil {
						signals++
						if detectedVersion == "" {
							detectedVersion = extractCapturedVersion(sub, src, rule.versionRegex)
						}
						matchedScript = true
						break
					}
				}
				if matchedScript {
					break
				}
			}
		}

		// 7. HTML <meta> Tags
		if len(rule.metaPatterns) > 0 && len(metaTags) > 0 {
			for metaKey, re := range rule.metaPatterns {
				if content, ok := metaTags[metaKey]; ok {
					if sub := re.FindStringSubmatch(content); sub != nil {
						signals++
						if detectedVersion == "" {
							detectedVersion = extractCapturedVersion(sub, content, rule.versionRegex)
						}
					}
				}
			}
		}

		// 8. Inline / Global JavaScript Signatures
		if len(rule.jsPatterns) > 0 && ev.Body != "" {
			for _, re := range rule.jsPatterns {
				if re.MatchString(ev.Body) {
					signals++
					break
				}
			}
		}

		// 9. Target / Redirected URL Patterns
		if len(rule.urlPatterns) > 0 && ev.URL != "" {
			for _, re := range rule.urlPatterns {
				if re.MatchString(ev.URL) {
					signals++
					break
				}
			}
		}

		// 10. Favicon MMH3 Hash
		if len(rule.iconHashes) > 0 && ev.FaviconMMH3 != nil {
			if _, ok := rule.iconHashes[*ev.FaviconMMH3]; ok {
				signals++
			}
		}

		if signals > 0 {
			conf := rule.baseConfidence
			if signals > 1 {
				conf = minInt(100, conf+(signals-1)*7)
			}

			key := strings.ToLower(rule.name)
			matchedMap[key] = models.TechMatch{
				Name:       rule.name,
				Category:   rule.category,
				Version:    detectedVersion,
				Confidence: conf,
			}

			for _, ex := range rule.excludes {
				excludedSet[strings.ToLower(strings.TrimSpace(ex))] = struct{}{}
			}
		}
	}

	// Resolve "implies" chains (e.g., WordPress -> PHP, Next.js -> React + Node.js)
	changed := true
	for changed {
		changed = false
		for key := range matchedMap {
			rule, ok := ruleIndexByName[key]
			if !ok {
				continue
			}
			for _, impName := range rule.implies {
				impKey := strings.ToLower(strings.TrimSpace(impName))
				if impKey == "" {
					continue
				}
				if _, already := matchedMap[impKey]; !already {
					if impRule, exists := ruleIndexByName[impKey]; exists {
						matchedMap[impKey] = models.TechMatch{
							Name:       impRule.name,
							Category:   impRule.category,
							Confidence: impRule.baseConfidence,
						}
						changed = true
					}
				}
			}
		}
	}

	// Apply "excludes" overrides (e.g., ASP.NET Core excludes legacy ASP.NET)
	for exKey := range excludedSet {
		delete(matchedMap, exKey)
	}

	results := make([]models.TechMatch, 0, len(matchedMap))
	for _, match := range matchedMap {
		results = append(results, match)
	}
	return results
}

func extractCapturedVersion(submatches []string, source string, versionRegex *regexp.Regexp) string {
	for i := 1; i < len(submatches); i++ {
		if v := strings.TrimSpace(submatches[i]); v != "" {
			return v
		}
	}
	if versionRegex != nil {
		if vSub := versionRegex.FindStringSubmatch(source); len(vSub) > 1 {
			return strings.TrimSpace(vSub[1])
		}
	}
	return ""
}

func getHeaderValuesCaseInsensitive(headers http.Header, lowerKey string) []string {
	if headers == nil {
		return nil
	}
	var out []string
	for k, vals := range headers {
		if strings.ToLower(k) == lowerKey {
			out = append(out, vals...)
		}
	}
	return out
}

func extractCookieNames(headers http.Header) map[string]struct{} {
	names := make(map[string]struct{})
	if headers == nil {
		return names
	}
	for _, rawCookie := range getHeaderValuesCaseInsensitive(headers, "set-cookie") {
		parts := strings.SplitN(rawCookie, ";", 2)
		kv := strings.SplitN(parts[0], "=", 2)
		if name := strings.ToLower(strings.TrimSpace(kv[0])); name != "" {
			names[name] = struct{}{}
		}
	}
	return names
}

func extractScriptSources(body string) []string {
	if body == "" {
		return nil
	}
	matches := scriptSrcRegex.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	sources := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) > 1 && m[1] != "" {
			sources = append(sources, m[1])
		}
	}
	return sources
}

func extractMetaTags(body string) map[string]string {
	tags := make(map[string]string)
	if body == "" {
		return tags
	}
	allTags := metaTagRegex.FindAllString(body, -1)
	for _, tag := range allTags {
		nameMatch := metaNameRegex.FindStringSubmatch(tag)
		contMatch := metaContRegex.FindStringSubmatch(tag)
		if len(nameMatch) > 1 && len(contMatch) > 1 {
			key := strings.ToLower(strings.TrimSpace(nameMatch[1]))
			if key != "" {
				tags[key] = strings.TrimSpace(contMatch[1])
			}
		}
	}
	return tags
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
