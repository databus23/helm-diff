package manifest

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log"
	"regexp"
	"strings"

	jsoniter "github.com/json-iterator/go"
	"gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// HookAnnotation is the annotation that makes Helm run a manifest as a
	// hook instead of managing it as a part of the release.
	HookAnnotation           = "helm.sh/hook"
	resourcePolicyAnnotation = "helm.sh/resource-policy"
)

var yamlSeparator = []byte("\n---\n")

// metadataLineRegex matches the top-level `metadata:` key of a manifest.
var metadataLineRegex = regexp.MustCompile(`^metadata:[ \t]*(#.*)?$`)

// stripEmptyMetadataKeys removes `labels:`/`annotations:` lines from content
// when their value is null or an empty mapping.
//
// Kubernetes treats a null or empty labels/annotations map exactly like an
// absent one, but charts frequently render the (empty) key anyway, e.g. via a
// conditional block:
//
//	metadata:
//	  name: example
//	  labels:
//
// A raw textual diff between such a manifest and one that omits the key
// reports a meaningless `- labels:` change. The removal is done line-based so
// the surrounding text keeps its original formatting; the parsed document is
// only consulted to confirm that the key really is null/empty (a `labels:`
// line followed by indented entries is left alone).
//
// Only the top-level `metadata:` block is inspected: a `labels:` line of the
// same indentation elsewhere (e.g. `spec.labels`) is data and is kept even
// when it is empty.
//
// See https://github.com/databus23/helm-diff/issues/1064
func stripEmptyMetadataKeys(content []byte) []byte {
	var doc map[interface{}]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return content
	}

	metadata, ok := doc["metadata"].(map[interface{}]interface{})
	if !ok {
		return content
	}

	// keys holds the keys to drop, in a fixed order.
	var keys []string
	for _, key := range []string{"labels", "annotations"} {
		if value, exists := metadata[key]; exists && isNullOrEmptyMap(value) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return content
	}

	lines := strings.Split(string(content), "\n")

	// Locate the top-level `metadata:` key and determine the indentation of
	// its direct children from the first line below it that carries content.
	childIndent := -1
	metadataLine := -1
	for i, line := range lines {
		if !metadataLineRegex.MatchString(line) {
			continue
		}
		metadataLine = i
		for j := i + 1; j < len(lines); j++ {
			if isBlankOrComment(lines[j]) {
				continue
			}
			childIndent = indentOf(lines[j])
			break
		}
		break
	}
	if childIndent <= 0 {
		return content
	}

	// The line to drop carries the key at the children's indentation with a
	// null value (nothing at all, `~`, `null`, `Null` or `NULL`) or an empty
	// flow mapping as value, optionally followed by a comment. The explicit
	// spellings matter because yaml.v2 renders a null value as `null`, which
	// is what `--normalize-manifests` produces from a bare `labels:`.
	keyLine := regexp.MustCompile(fmt.Sprintf(
		`^ {%d}(?:%s):[ \t]*(?:\{[ \t]*\}|~|null|Null|NULL)?[ \t]*(#.*)?$`,
		childIndent, strings.Join(keys, "|")))

	// Only lines inside the top-level metadata block may be dropped: the
	// block ends at the next non-blank, non-comment line without indentation.
	// Keys with the same name and indentation elsewhere (e.g. `spec.labels`)
	// are data and must be left untouched.
	inMetadata := false
	kept := make([]string, 0, len(lines))
	for i, line := range lines {
		if i == metadataLine {
			inMetadata = true
		} else if inMetadata && startsTopLevelKey(line) {
			inMetadata = false
		}

		if inMetadata && keyLine.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}

	return []byte(strings.Join(kept, "\n"))
}

// isNullOrEmptyMap reports whether value is null or an empty mapping, the two
// forms Kubernetes treats exactly like an absent key.
func isNullOrEmptyMap(value interface{}) bool {
	if value == nil {
		return true
	}
	m, ok := value.(map[interface{}]interface{})
	return ok && len(m) == 0
}

// isBlankOrComment reports whether line carries no YAML content.
func isBlankOrComment(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" || trimmed[0] == '#'
}

// indentOf returns the number of leading spaces and tabs of line.
func indentOf(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// startsTopLevelKey reports whether line is a non-blank, non-comment line
// that begins at column 0, i.e. the start of a new top-level key.
func startsTopLevelKey(line string) bool {
	return !isBlankOrComment(line) && indentOf(line) == 0
}

// MappingResult to store result of diff
type MappingResult struct {
	Name           string
	Kind           string
	Content        string
	ResourcePolicy string
	// Source is the template file named by the "# Source:" comment of the
	// manifest, or empty when it has none.
	Source string
}

type metadata struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string
	Metadata   struct {
		Namespace   string
		Name        string
		Annotations map[string]string
	}
}

func (m metadata) String() string {
	apiBase := m.APIVersion
	sp := strings.Split(apiBase, "/")
	if len(sp) > 1 {
		apiBase = strings.Join(sp[:len(sp)-1], "/")
	}
	name := m.Metadata.Name
	if a := m.Metadata.Annotations; a != nil {
		if baseName, ok := a["helm-diff/base-name"]; ok {
			name = baseName
		}
	}
	return fmt.Sprintf("%s, %s, %s (%s)", m.Metadata.Namespace, name, m.Kind, apiBase)
}

func scanYamlSpecs(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.Index(data, yamlSeparator); i >= 0 {
		// We have a full newline-terminated line.
		return i + len(yamlSeparator), data[0:i], nil
	}
	// If we're at EOF, we have a final, non-terminated line. Return it.
	if atEOF {
		return len(data), data, nil
	}
	// Request more data.
	return 0, nil, nil
}

// Parse parses manifest bytes into MappingResult
func Parse(manifest []byte, defaultNamespace string, normalizeManifests bool, excludedHooks ...string) map[string]*MappingResult {
	scanner := bufio.NewScanner(io.MultiReader(strings.NewReader("\n"), bytes.NewReader(manifest)))
	scanner.Split(scanYamlSpecs)
	// Allow for tokens (specs) up to 10MiB in size
	scanner.Buffer(make([]byte, bufio.MaxScanTokenSize), 10485760)

	result := make(map[string]*MappingResult)

	for scanner.Scan() {
		content := bytes.TrimSpace(scanner.Bytes())
		if len(content) == 0 {
			continue
		}

		parsed, err := parseContent(content, defaultNamespace, normalizeManifests, excludedHooks...)
		if err != nil {
			log.Fatalf("%v", err)
		}

		for _, p := range parsed {
			name := p.Name

			if _, ok := result[name]; ok {
				log.Printf("Error: Found duplicate key %#v in manifest", name)
			} else {
				result[name] = p
			}
		}
	}
	if err := scanner.Err(); err != nil {
		log.Fatalf("Error reading input: %s", err)
	}
	return result
}

func ParseObject(object runtime.Object, defaultNamespace string, excludedHooks ...string) (*MappingResult, string, error) {
	json, _ := jsoniter.ConfigCompatibleWithStandardLibrary.Marshal(object)
	var objectMap map[string]interface{}
	err := jsoniter.Unmarshal(json, &objectMap)
	if err != nil {
		return nil, "", fmt.Errorf("could not unmarshal byte sequence: %w", err)
	}

	metadata := objectMap["metadata"].(map[string]interface{})
	var oldRelease string
	if a := metadata["annotations"]; a != nil {
		annotations := a.(map[string]interface{})
		if releaseNs, ok := annotations["meta.helm.sh/release-namespace"].(string); ok {
			oldRelease += releaseNs + "/"
		}
		if releaseName, ok := annotations["meta.helm.sh/release-name"].(string); ok {
			oldRelease += releaseName
		}
	}

	// Clean namespace metadata as it exists in Kubernetes but not in Helm manifest
	purgedObj, _ := deleteStatusAndTidyMetadata(json)

	content, err := yaml.Marshal(purgedObj)
	if err != nil {
		return nil, "", err
	}

	result, err := parseContent(content, defaultNamespace, true, excludedHooks...)
	if err != nil {
		return nil, "", err
	}

	if len(result) != 1 {
		return nil, "", fmt.Errorf("failed to parse content of Kubernetes resource %s", metadata["name"])
	}

	result[0].Content = strings.TrimSuffix(result[0].Content, "\n")

	return result[0], oldRelease, nil
}

func parseContent(content []byte, defaultNamespace string, normalizeManifests bool, excludedHooks ...string) ([]*MappingResult, error) {
	var parsedMetadata metadata
	if err := yaml.Unmarshal(content, &parsedMetadata); err != nil {
		log.Fatalf("YAML unmarshal error: %s\nCan't unmarshal %s", err, content)
	}

	// Skip content without any metadata. It is probably a template that
	// only contains comments in the current state.
	if parsedMetadata.APIVersion == "" && parsedMetadata.Kind == "" {
		return nil, nil
	}

	if strings.HasSuffix(parsedMetadata.Kind, "List") && hasItems(content) {
		type ListV1 struct {
			Items []yaml.MapSlice `yaml:"items"`
		}

		var list ListV1

		if err := yaml.Unmarshal(content, &list); err != nil {
			log.Fatalf("YAML unmarshal error: %s\nCan't unmarshal %s", err, content)
		}

		var result []*MappingResult

		for _, item := range list.Items {
			subcontent, err := yaml.Marshal(item)
			if err != nil {
				log.Printf("YAML marshal error: %s\nCan't marshal %v", err, item)
			}

			subs, err := parseContent(subcontent, defaultNamespace, normalizeManifests, excludedHooks...)
			if err != nil {
				return nil, fmt.Errorf("Parsing YAML list item: %w", err)
			}

			result = append(result, subs...)
		}

		return result, nil
	}

	// Read before normalizing, which drops comments.
	source := sourceTemplate(content)

	if normalizeManifests {
		var normalizeErr error
		content, normalizeErr = normalizeContent(content)
		if normalizeErr != nil {
			log.Fatalf("Error normalizing manifests: %v", normalizeErr)
		}
	}

	// Remove `labels:`/`annotations:` keys that are null or empty: they are
	// semantically identical to an absent key, yet a textual diff between a
	// manifest rendering the empty key and one omitting it would otherwise
	// report a meaningless change (#1064).
	content = stripEmptyMetadataKeys(content)

	if isHook(parsedMetadata, excludedHooks...) {
		return nil, nil
	}

	if parsedMetadata.Metadata.Namespace == "" {
		parsedMetadata.Metadata.Namespace = defaultNamespace
	}

	name := parsedMetadata.String()
	return []*MappingResult{
		{
			Name:           name,
			Kind:           parsedMetadata.Kind,
			Content:        string(content),
			ResourcePolicy: parsedMetadata.Metadata.Annotations[resourcePolicyAnnotation],
			Source:         source,
		},
	}, nil
}

// sourceTemplate returns the template file named by the "# Source:" comment
// that Helm puts on the first line of a rendered manifest.
func sourceTemplate(content []byte) string {
	line, _, _ := bytes.Cut(content, []byte("\n"))
	source, found := bytes.CutPrefix(line, []byte("# Source: "))
	if !found {
		return ""
	}
	return string(source)
}

// hasItems reports whether the document has a top-level items field. Like the
// Kubernetes decoders, only such a document is read as a list: a custom
// resource whose kind merely ends in "List" is a single object.
func hasItems(content []byte) bool {
	var doc map[interface{}]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return false
	}
	_, ok := doc["items"]
	return ok
}

func normalizeContent(content []byte) ([]byte, error) {
	// Unmarshal and marshal again content to normalize yaml structure
	// This avoids style differences to show up as diffs but it can
	// make the output different from the original template (since it is in normalized form)
	var object map[interface{}]interface{}
	if err := yaml.Unmarshal(content, &object); err != nil {
		return nil, err
	}
	normalizedContent, err := yaml.Marshal(object)
	if err != nil {
		return nil, err
	}
	return normalizedContent, nil
}

func isHook(metadata metadata, hooks ...string) bool {
	for _, hook := range hooks {
		if metadata.Metadata.Annotations[HookAnnotation] == hook {
			return true
		}
	}
	return false
}
