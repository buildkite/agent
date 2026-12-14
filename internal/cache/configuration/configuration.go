package configuration

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed templates.yml
var templatesYAML []byte

// ExpandCacheConfiguration fills in each cache that names a template from the
// built-in templates in templates.yml. The cache's name goes in front of the
// template's cache_key, and a cache_key or target_paths set on the cache
// replaces the template's. Cache keys are resolved at send time (see
// ResolveCacheKey), so nothing else is expanded at load time.
func ExpandCacheConfiguration(caches []Cache) ([]Cache, error) {
	templates, err := loadTemplates()
	if err != nil {
		return nil, err
	}
	for i, cache := range caches {
		if cache.Template == "" {
			continue
		}
		template, ok := templates[cache.Template]
		if !ok {
			return nil, fmt.Errorf("cache %q: unknown template %q (available templates: %s)",
				cache.Name, cache.Template, strings.Join(slices.Sorted(maps.Keys(templates)), ", "))
		}
		if len(cache.CacheKey) == 0 {
			cache.CacheKey = append([]KeyPart{{Source: SourceLiteral, Arg: cache.Name}}, template.CacheKey...)
		}
		if len(cache.TargetPaths) == 0 {
			cache.TargetPaths = template.TargetPaths
		}
		caches[i] = cache
	}
	return caches, nil
}

func loadTemplates() (map[string]Cache, error) {
	var file struct {
		Templates map[string]Cache `yaml:"templates"`
	}
	if err := yaml.Unmarshal(templatesYAML, &file); err != nil {
		return nil, fmt.Errorf("failed to parse built-in cache templates: %w", err)
	}
	return file.Templates, nil
}
