package useragent

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListExamples runs every example the list gives through Classify and expects the entry
// it is listed under, which is the check the list's own tests make
func TestListExamples(t *testing.T) {
	c, err := New()
	require.NoError(t, err)
	files := map[Kind]string{Bot: "bots", App: "apps", Library: "libraries", Browser: "browsers"}
	checked := 0
	for kind, name := range files {
		b, err := dataFS.ReadFile("data/" + name + ".json")
		require.NoError(t, err)
		var file struct {
			Entries []struct {
				Name     string   `json:"name"`
				Examples []string `json:"examples"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(b, &file))
		for _, e := range file.Entries {
			for _, ex := range e.Examples {
				got := c.Classify(ex)
				assert.Equal(t, kind, got.Kind, "%s example %q", e.Name, ex)
				assert.Equal(t, e.Name, got.Name, "%s example %q", e.Name, ex)
				checked++
			}
		}
	}
	assert.Greater(t, checked, 1000, "the list ships over a thousand examples")
}

// TestDeviceExamples checks each device example against its own pattern, as the list's tests
// do. Device examples are not checked by first match there, and are not here: in the pinned
// files "Watch/1140 CFNetwork/..." is listed under Apple Watch, but the earlier Apple iPhone
// pattern matches CFNetwork first.
func TestDeviceExamples(t *testing.T) {
	c, err := New()
	require.NoError(t, err)
	b, err := dataFS.ReadFile("data/devices.json")
	require.NoError(t, err)
	var file struct {
		Entries []struct {
			Name     string   `json:"name"`
			Examples []string `json:"examples"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(b, &file))
	require.Len(t, c.devices, len(file.Entries))
	for i, e := range file.Entries {
		require.Equal(t, e.Name, c.devices[i].name)
		for _, ex := range e.Examples {
			assert.True(t, c.devices[i].re.MatchString(ex), "device %s example %q", e.Name, ex)
		}
	}
}

func TestClassify(t *testing.T) {
	c, err := New()
	require.NoError(t, err)
	tests := []struct {
		ua   string
		want Agent
	}{
		{ua: "Podcasts/4025.510.6 CFNetwork/3860.500.112 Darwin/25.4.0",
			want: Agent{Name: "Apple Podcasts", Kind: App, Device: "Apple iPhone", Category: "mobile"}},
		{ua: "Overcast/3.0 (+http://overcast.fm/; iOS podcast app)",
			want: Agent{Name: "Overcast", Kind: App, Device: "Apple iPhone", Category: "mobile"}},
		{ua: "AntennaPod/3.5.0", want: Agent{Name: "AntennaPod", Kind: App, Device: "Android Phone", Category: "mobile"}},
		{ua: "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", want: Agent{Name: "Googlebot", Kind: Bot}},
		{ua: "", want: Agent{}},
		{ua: "something nobody lists/1.0", want: Agent{}},
	}
	for _, tc := range tests {
		t.Run(tc.ua, func(t *testing.T) {
			got := c.Classify(tc.ua)
			assert.Equal(t, tc.want.Name, got.Name)
			assert.Equal(t, tc.want.Kind, got.Kind)
			if tc.want.Device != "" {
				assert.Equal(t, tc.want.Device, got.Device)
				assert.Equal(t, tc.want.Category, got.Category)
			}
			assert.Equal(t, got, c.Classify(tc.ua), "the cached answer is the same")
		})
	}
}

func TestClassifyDropsNewlines(t *testing.T) {
	c, err := New()
	require.NoError(t, err)
	assert.Equal(t, c.Classify("Overcast/3.0 (+http://overcast.fm/; iOS podcast app)"),
		c.Classify("Overcast/3.0\r\n (+http://overcast.fm/; iOS podcast app)"))
}
