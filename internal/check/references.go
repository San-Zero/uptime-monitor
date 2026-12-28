package check

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// defaultReferences belong to three companies that do not depend on each
// other. They are domains, not IP addresses, so that a broken DNS counts as a
// broken network.
var defaultReferences = []string{
	"https://www.google.com/generate_204",
	"https://www.cloudflare.com/cdn-cgi/trace",
	"https://www.apple.com/library/test/success.html",
}

// ParseReferences reads a list of reference URLs separated by commas. An empty
// setting gives the default ones. Load tests must set their own, because they
// may not send their requests to other people's sites.
func ParseReferences(setting string) ([]string, error) {
	if strings.TrimSpace(setting) == "" {
		return defaultReferences, nil
	}
	var references []string
	for entry := range strings.SplitSeq(setting, ",") {
		entry = strings.TrimSpace(entry)
		if err := checkReference(entry); err != nil {
			return nil, fmt.Errorf("reference site %q: %w", entry, err)
		}
		references = append(references, entry)
	}
	return references, nil
}

// checkReference finds the mistakes that would make a reference site never
// answer. Without a working one, every site that is down would be "unknown".
func checkReference(entry string) error {
	u, err := url.Parse(entry)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("want a URL, such as https://example.com/")
	}
	return nil
}
