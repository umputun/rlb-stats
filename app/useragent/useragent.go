// Package useragent names the podcast app, bot, library or browser behind a User-Agent header,
// using the pattern files of the Open Podcast Analytics Working Group's user-agents-v2 list
// (https://github.com/opawg/user-agents-v2, MIT licence, copied in data/ with its LICENSE).
//
// The data files are a pinned copy. To update them, replace data/*.json with the files from
// the list's src directory at a newer commit and record that commit in DataCommit; the
// examples test checks every example in the new files.
package useragent

import (
	"embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// DataCommit is the commit of opawg/user-agents-v2 the files in data/ come from
const DataCommit = "990b10f16277d812b1e7ae1b4470893fa6b08b3e"

//go:embed data/*.json
var dataFS embed.FS

// Kind is which list an agent was found in
type Kind string

// kinds of agent, in the order the list says to try them
const (
	Bot     Kind = "bot"
	App     Kind = "app"
	Library Kind = "library"
	Browser Kind = "browser"
	Unknown Kind = ""
)

// Agent is what a User-Agent header identifies
type Agent struct {
	Name     string // entry name from the list, e.g. "Apple Podcasts", "Overcast"; empty when unknown
	Kind     Kind
	Device   string // device entry name, e.g. "iPhone"; empty for bots and when unknown
	Category string // device category: mobile, computer, smart_speaker, smart_tv, watch, auto
}

// entry is one compiled pattern of a list file
type entry struct {
	name     string
	category string
	re       *regexp.Regexp
}

// Classifier matches User-Agent headers against the list. It caches results, since a log
// repeats the same few hundred agents, and is safe for concurrent use.
type Classifier struct {
	kinds   []Kind
	lists   map[Kind][]entry
	devices []entry

	mu    sync.Mutex
	cache map[string]Agent
}

// cacheSize bounds the result cache; it is cleared when full
const cacheSize = 10000

// New compiles the embedded pattern files
func New() (*Classifier, error) {
	c := &Classifier{kinds: []Kind{Bot, App, Library, Browser}, lists: map[Kind][]entry{}, cache: map[string]Agent{}}
	files := map[Kind]string{Bot: "bots", App: "apps", Library: "libraries", Browser: "browsers"}
	for _, k := range c.kinds {
		entries, err := load(files[k])
		if err != nil {
			return nil, err
		}
		c.lists[k] = entries
	}
	devices, err := load("devices")
	if err != nil {
		return nil, err
	}
	c.devices = devices
	return c, nil
}

// load compiles one pattern file
func load(name string) ([]entry, error) {
	b, err := dataFS.ReadFile("data/" + name + ".json")
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	var file struct {
		Entries []struct {
			Name     string `json:"name"`
			Pattern  string `json:"pattern"`
			Category string `json:"category"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(b, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	entries := make([]entry, 0, len(file.Entries))
	for _, e := range file.Entries {
		re, err := regexp.Compile(e.Pattern)
		if err != nil {
			return nil, fmt.Errorf("compile %s pattern of %q: %w", name, e.Name, err)
		}
		entries = append(entries, entry{name: e.Name, category: e.Category, re: re})
	}
	return entries, nil
}

// Classify returns the agent a User-Agent header identifies: the first entry matching it in
// bots, apps, libraries and browsers, in that order, and for anything but a bot the first
// matching device. An empty or unmatched header gives an Agent with Kind Unknown.
func (c *Classifier) Classify(ua string) Agent {
	// the list's algorithm drops newlines first; only bad actors send them
	ua = strings.NewReplacer("\r", "", "\n", "").Replace(ua)
	if ua == "" {
		return Agent{}
	}
	c.mu.Lock()
	if a, ok := c.cache[ua]; ok {
		c.mu.Unlock()
		return a
	}
	c.mu.Unlock()

	a := c.match(ua)

	c.mu.Lock()
	if len(c.cache) >= cacheSize {
		clear(c.cache)
	}
	c.cache[ua] = a
	c.mu.Unlock()
	return a
}

func (c *Classifier) match(ua string) Agent {
	var a Agent
	for _, k := range c.kinds {
		if e, ok := first(c.lists[k], ua); ok {
			a = Agent{Name: e.name, Kind: k}
			break
		}
	}
	if a.Kind == Bot {
		return a
	}
	if d, ok := first(c.devices, ua); ok {
		a.Device, a.Category = d.name, d.category
	}
	return a
}

// first returns the first entry whose pattern matches ua
func first(entries []entry, ua string) (entry, bool) {
	for _, e := range entries {
		if e.re.MatchString(ua) {
			return e, true
		}
	}
	return entry{}, false
}
