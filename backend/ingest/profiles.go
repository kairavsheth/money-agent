package ingest

import (
	"embed"
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed profiles/*.yaml
var profileFS embed.FS

// Profile describes one statement CSV layout. Column lists are header names to look for,
// compared case-insensitively after trimming.
type Profile struct {
	Name           string   `yaml:"name"`
	HeaderContains []string `yaml:"header_contains"`
	Columns        struct {
		Date        []string `yaml:"date"`
		Description []string `yaml:"description"`
		Ref         []string `yaml:"ref"`
		Debit       []string `yaml:"debit"`
		Credit      []string `yaml:"credit"`
		Amount      []string `yaml:"amount"`    // signed, or unsigned with a direction column
		Direction   []string `yaml:"direction"` // Dr/Cr
		Balance     []string `yaml:"balance"`
	} `yaml:"columns"`
	DirectionValues struct {
		Debit  []string `yaml:"debit"`
		Credit []string `yaml:"credit"`
	} `yaml:"direction_values"`
	DateFormats []string `yaml:"date_formats"`
}

// LoadProfile returns a built-in profile by name.
func LoadProfile(name string) (*Profile, error) {
	b, err := profileFS.ReadFile("profiles/" + name + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("unknown statement profile %q", name)
	}
	var p Profile
	if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("profile %s: %w", name, err)
	}
	return &p, nil
}

// ProfileNames lists the built-in profiles.
func ProfileNames() []string {
	ents, _ := profileFS.ReadDir("profiles")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".yaml"))
	}
	return out
}

func (p *Profile) parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, f := range p.DateFormats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("date %q matches none of the profile's formats", s)
}
