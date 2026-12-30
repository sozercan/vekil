package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sozercan/vekil/proxy"
)

var (
	markdownFence     = regexp.MustCompile("(?ms)^```.*?^```")
	markdownLink      = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	markdownHeading   = regexp.MustCompile(`(?m)^#{1,6}\s+(.*)$`)
	markdownLinkLabel = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	markdownSlugStrip = regexp.MustCompile(`[^\p{L}\p{N}_\- ]`)
)

func markdownFiles(t *testing.T) []string {
	t.Helper()
	files := []string{"README.md", "AGENTS.md"}
	err := filepath.WalkDir("docs", func(path string, _ os.DirEntry, err error) error {
		if err == nil && filepath.Ext(path) == ".md" {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func markdownAnchors(text string) map[string]bool {
	anchors := map[string]bool{}
	for _, match := range markdownHeading.FindAllStringSubmatch(markdownFence.ReplaceAllString(text, ""), -1) {
		heading := markdownLinkLabel.ReplaceAllString(match[1], "$1")
		slug := markdownSlugStrip.ReplaceAllString(strings.ToLower(strings.TrimSpace(heading)), "")
		slug = strings.ReplaceAll(slug, " ", "-")
		anchor := slug
		for repeat := 1; anchors[anchor]; repeat++ {
			anchor = fmt.Sprintf("%s-%d", slug, repeat)
		}
		anchors[anchor] = true
	}
	return anchors
}

func TestDocumentationLinksResolve(t *testing.T) {
	for _, file := range markdownFiles(t) {
		text := strings.ReplaceAll(readFile(t, file), "\r\n", "\n")
		for _, match := range markdownLink.FindAllStringSubmatch(markdownFence.ReplaceAllString(text, ""), -1) {
			target, anchor, _ := strings.Cut(match[1], "#")
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			path, linked := file, text
			if target != "" {
				path = filepath.Join(filepath.Dir(file), filepath.FromSlash(target))
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%s links to missing path %s", file, match[1])
					continue
				}
			}
			if anchor == "" || filepath.Ext(path) != ".md" {
				continue
			}
			if path != file {
				linked = strings.ReplaceAll(readFile(t, path), "\r\n", "\n")
			}
			if !markdownAnchors(linked)[anchor] {
				t.Errorf("%s links to missing heading %s", file, match[1])
			}
		}
	}
}

func TestDocumentationIndexListsEveryGuide(t *testing.T) {
	index := readFile(t, filepath.Join("docs", "README.md"))
	guides, err := filepath.Glob(filepath.Join("docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, guide := range guides {
		if name := filepath.Base(guide); name != "README.md" && !strings.Contains(index, "("+name+")") {
			t.Errorf("docs/README.md does not list %s", name)
		}
	}
}

func TestServerFlagsAreDocumented(t *testing.T) {
	var docs strings.Builder
	for _, file := range markdownFiles(t) {
		docs.WriteString(readFile(t, file))
	}
	flags := flag.NewFlagSet("documentation", flag.ContinueOnError)
	registerServeFlags(flags)
	flags.VisitAll(func(f *flag.Flag) {
		if !strings.Contains(docs.String(), "`--"+f.Name) {
			t.Errorf("server flag --%s is not documented", f.Name)
		}
	})
}

func TestExampleProviderConfigsAreValid(t *testing.T) {
	examples, err := filepath.Glob(filepath.Join("examples", "*.yaml"))
	if err != nil || len(examples) == 0 {
		t.Fatalf("examples = %v, %v", examples, err)
	}
	environmentKey := regexp.MustCompile(`(?m)^\s*api_key_env:\s*(\S+)`)
	for _, example := range examples {
		t.Run(filepath.Base(example), func(t *testing.T) {
			for _, match := range environmentKey.FindAllStringSubmatch(readFile(t, example), -1) {
				t.Setenv(match[1], "test-key")
			}
			if err := proxy.ValidateProvidersConfigFile(example); err != nil {
				t.Fatal(err)
			}
		})
	}
}
