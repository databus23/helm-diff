package diff

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/aryann/difflib"
	"github.com/mgutz/ansi"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/databus23/helm-diff/v3/manifest"
)

// Options are all the options to be passed to generate a diff
type Options struct {
	OutputFormat              string
	OutputContext             int
	StripTrailingCR           bool
	ShowSecrets               bool
	ShowSecretsDecoded        bool
	SuppressedKinds           []string
	FindRenames               float32
	SuppressedOutputLineRegex []string
	DiffToolCommand           string

	// diffToolEnvIgnored stops the HELM_DIFF_TOOL environment variable from
	// being consulted, set when an explicit flag supersedes the environment.
	diffToolEnvIgnored bool
}

const kindSecret = "Secret"

const (
	// Output formats accepted by setupReportFormat.
	outputFormatDiff       = "diff"
	outputFormatSimple     = "simple"
	outputFormatTemplate   = "template"
	outputFormatJSON       = "json"
	outputFormatStructured = "structured"
	outputFormatDyff       = "dyff"

	// Change types recorded on report entries.
	changeTypeAdd              = "ADD"
	changeTypeRemove           = "REMOVE"
	changeTypeModify           = "MODIFY"
	changeTypeModifySuppressed = "MODIFY_SUPPRESSED"
	changeTypeOwnership        = "OWNERSHIP"
)

// StructuredOutput returns true when the structured JSON output is requested
// except when using a diff tool, whose input is the line diffs that structured
// output skips.
func (o *Options) StructuredOutput() bool {
	return o != nil && o.OutputFormat == outputFormatStructured && !o.DiffTool()
}

// DiffTool reports whether the diff is rendered by an external tool, requested
// either with --diff-tool or through the HELM_DIFF_TOOL environment variable.
// The external tool overrides the built-in outputs, except that an explicit
// flag supersedes the environment variable (see IgnoreDiffToolEnvVar).
func (o *Options) DiffTool() bool {
	return o != nil && o.configuredDiffToolCommand() != ""
}

// configuredDiffToolCommand resolves the command for the external diff tool
// in one place. The resolved value is what installs the tool printer
// (DiffTool) and what the report carries to print time, so setup and rendering
// cannot drift apart. Once an explicit flag supersedes HELM_DIFF_TOOL the
// environment is not consulted at all — not even as a fallback for a blank
// --diff-tool.
func (o *Options) configuredDiffToolCommand() string {
	if o.diffToolEnvIgnored {
		return strings.TrimSpace(o.DiffToolCommand)
	}

	return diffToolCommand(o.DiffToolCommand)
}

// IgnoreDiffToolEnvVar stops the HELM_DIFF_TOOL environment variable from being
// consulted. It implements the "explicit flag over environment" precedence: a
// command requested with --diff-tool is authoritative even when empty, and an
// explicitly requested built-in output must not be silently overridden by a
// variable inherited e.g. from a shell profile.
func (o *Options) IgnoreDiffToolEnvVar() {
	if o != nil {
		o.diffToolEnvIgnored = true
	}
}

type OwnershipDiff struct {
	OldRelease string
	NewRelease string
}

// Manifests diff on manifests
func Manifests(oldIndex, newIndex map[string]*manifest.MappingResult, options *Options, to io.Writer) bool {
	return ManifestsOwnership(oldIndex, newIndex, nil, options, to)
}

func ManifestsOwnership(oldIndex, newIndex map[string]*manifest.MappingResult, newOwnedReleases map[string]OwnershipDiff, options *Options, to io.Writer) bool {
	seenAnyChanges, report, err := generateReport(oldIndex, newIndex, newOwnedReleases, options)
	if err != nil {
		panic(err)
	}

	report.print(to)
	report.printImmutableWarnings(os.Stderr)
	report.clean()
	return seenAnyChanges
}

func ManifestReport(oldIndex, newIndex map[string]*manifest.MappingResult, options *Options) (*Report, error) {
	_, report, err := generateReport(oldIndex, newIndex, nil, options)

	return report, err
}

func generateReport(oldIndex, newIndex map[string]*manifest.MappingResult, newOwnedReleases map[string]OwnershipDiff, options *Options) (bool, *Report, error) {
	report := Report{
		findRenames:     options.FindRenames,
		outputContext:   options.OutputContext,
		diffToolCommand: options.configuredDiffToolCommand(),
	}
	if options.DiffTool() {
		// A configured diff tool replaces whatever built-in output was selected.
		setupDiffToolReport(&report)
	} else {
		report.setupReportFormat(options.OutputFormat)
	}
	var possiblyRemoved []string

	// Report the ownership changes in a stable order, sorted by resource like
	// the other changes, rather than in the random order of map iteration.
	for _, name := range slices.Sorted(maps.Keys(newOwnedReleases)) {
		ownership := newOwnedReleases[name]
		diff := diffStrings(ownership.OldRelease, ownership.NewRelease, true)
		report.addEntry(name, options.SuppressedKinds, "", 0, diff, changeTypeOwnership, nil, "")
	}

	for _, key := range sortedKeys(oldIndex) {
		oldContent := oldIndex[key]

		if newContent, ok := newIndex[key]; ok {
			// modified?
			report.addImmutableWarning(key, oldContent, newContent)
			doDiff(&report, key, oldContent, newContent, options)
		} else {
			possiblyRemoved = append(possiblyRemoved, key)
		}
	}

	var possiblyAdded []string
	for _, key := range sortedKeys(newIndex) {
		if _, ok := oldIndex[key]; !ok {
			possiblyAdded = append(possiblyAdded, key)
		}
	}

	removed, added := contentSearch(&report, possiblyRemoved, oldIndex, possiblyAdded, newIndex, options)

	for _, key := range removed {
		oldContent := oldIndex[key]
		if oldContent.ResourcePolicy != "keep" {
			doDiff(&report, key, oldContent, nil, options)
		}
	}

	for _, key := range added {
		newContent := newIndex[key]
		doDiff(&report, key, nil, newContent, options)
	}

	seenAnyChanges := len(report.Entries) > 0

	report, err := doSuppress(report, options.SuppressedOutputLineRegex)

	return seenAnyChanges, &report, err
}

func doSuppress(report Report, suppressedOutputLineRegex []string) (Report, error) {
	if len(report.Entries) == 0 || len(suppressedOutputLineRegex) == 0 {
		return report, nil
	}

	filteredReport := report
	filteredReport.Entries = []ReportEntry{}

	var suppressOutputRegexes []*regexp.Regexp

	for _, suppressOutputRegex := range suppressedOutputLineRegex {
		regex, err := regexp.Compile(suppressOutputRegex)
		if err != nil {
			return Report{}, err
		}

		suppressOutputRegexes = append(suppressOutputRegexes, regex)
	}

	for _, entry := range report.Entries {
		var diffs []difflib.DiffRecord

	DIFFS:
		for _, diff := range entry.Diffs {
			for _, suppressOutputRegex := range suppressOutputRegexes {
				if suppressOutputRegex.MatchString(diff.Payload) {
					continue DIFFS
				}
			}

			diffs = append(diffs, diff)
		}

		containsDiff := false

		// Add entry to the report, if diffs are present.
		for _, diff := range diffs {
			if diff.Delta.String() != " " {
				containsDiff = true
				break
			}
		}

		diffRecords := []difflib.DiffRecord{}
		switch {
		case containsDiff:
			diffRecords = diffs
		case entry.ChangeType == changeTypeModify:
			entry.ChangeType = changeTypeModifySuppressed
		}

		entry.Diffs = diffRecords
		filteredReport.Entries = append(filteredReport.Entries, entry)
	}

	return filteredReport, nil
}

func actualChanges(diff []difflib.DiffRecord) int {
	changes := 0
	for _, record := range diff {
		if record.Delta != difflib.Common {
			changes++
		}
	}
	return changes
}

const (
	renameDetectionMinLengthRatio float32 = 0.1
	renameDetectionMaxLengthRatio float32 = 10.0
)

func contentSearch(report *Report, possiblyRemoved []string, oldIndex map[string]*manifest.MappingResult, possiblyAdded []string, newIndex map[string]*manifest.MappingResult, options *Options) ([]string, []string) {
	if options.FindRenames <= 0 {
		return possiblyRemoved, possiblyAdded
	}

	var removed []string

	for _, removedKey := range possiblyRemoved {
		oldContent := oldIndex[removedKey]
		var smallestKey string
		var smallestFraction float32 = math.MaxFloat32
		for _, addedKey := range possiblyAdded {
			newContent := newIndex[addedKey]
			if oldContent.Kind != newContent.Kind {
				continue
			}

			oldLen := len(oldContent.Content)
			newLen := len(newContent.Content)
			if oldLen == 0 || newLen == 0 {
				continue
			}
			// Skip the length-ratio filter for Secrets: their raw content length can
			// differ greatly from the post-processed (redacted/decoded) length, so the
			// ratio would be an unreliable predictor of content similarity.
			if oldContent.Kind != kindSecret {
				ratio := float32(oldLen) / float32(newLen)
				if ratio < renameDetectionMinLengthRatio || ratio > renameDetectionMaxLengthRatio {
					continue
				}
			}

			// Compare copies: doDiff redacts or decodes the secrets it reports itself,
			// and a secret that is already redacted does not parse a second time.
			oldCandidate, newCandidate := *oldContent, *newContent
			switch {
			case options.ShowSecretsDecoded:
				decodeSecrets(&oldCandidate, &newCandidate)
			case !options.ShowSecrets:
				redactSecrets(&oldCandidate, &newCandidate)
			}

			diff := diffMappingResults(&oldCandidate, &newCandidate, options.StripTrailingCR)
			delta := actualChanges(diff)
			if delta == 0 || len(diff) == 0 {
				continue
			}
			fraction := float32(delta) / float32(len(diff))
			if fraction > 0 && fraction < smallestFraction {
				smallestKey = addedKey
				smallestFraction = fraction
			}
		}

		if smallestFraction < options.FindRenames {
			index := sort.SearchStrings(possiblyAdded, smallestKey)
			possiblyAdded = append(possiblyAdded[:index], possiblyAdded[index+1:]...)
			newContent := newIndex[smallestKey]
			doDiff(report, removedKey, oldContent, newContent, options)
		} else {
			removed = append(removed, removedKey)
		}
	}

	return removed, possiblyAdded
}

func doDiff(report *Report, key string, oldContent *manifest.MappingResult, newContent *manifest.MappingResult, options *Options) {
	if oldContent != nil && newContent != nil && oldContent.Content == newContent.Content {
		return
	}
	switch {
	case options.ShowSecretsDecoded:
		decodeSecrets(oldContent, newContent)
	case !options.ShowSecrets:
		redactSecrets(oldContent, newContent)
	}

	var changeType string
	var subjectKind string
	var diffs []difflib.DiffRecord
	switch {
	case oldContent == nil:
		changeType = changeTypeAdd
		if newContent != nil {
			subjectKind = newContent.Kind
		}
		if !options.StructuredOutput() && newContent != nil {
			emptyMapping := &manifest.MappingResult{}
			diffs = diffMappingResults(emptyMapping, newContent, options.StripTrailingCR)
		}
	case newContent == nil:
		changeType = changeTypeRemove
		subjectKind = oldContent.Kind
		if !options.StructuredOutput() {
			emptyMapping := &manifest.MappingResult{}
			diffs = diffMappingResults(oldContent, emptyMapping, options.StripTrailingCR)
		}
	default:
		changeType = changeTypeModify
		subjectKind = oldContent.Kind
		if !options.StructuredOutput() {
			diffs = diffMappingResults(oldContent, newContent, options.StripTrailingCR)
			if actualChanges(diffs) == 0 {
				return
			}
		}
	}

	var structured *StructuredEntry
	if options.StructuredOutput() {
		entry, err := buildStructuredEntry(key, changeType, subjectKind, options.SuppressedKinds, oldContent, newContent)
		if err != nil {
			// Log warning and omit field-level changes for this entry
			// printStructuredReport() will still output a basic entry with name and changeType
			fmt.Fprintf(os.Stderr, "Warning: failed to build structured entry for %s (kind: %s, changeType: %s): %v\n",
				key, subjectKind, changeType, err)
		} else {
			if changeType == changeTypeModify && !entry.ChangesSuppressed && len(entry.Changes) == 0 {
				return
			}
			structured = entry
		}
	}

	// The manifest key identifies the resource for the machine-readable
	// outputs, which report it instead of the key the resources were matched
	// by. The old resource is the subject of a modification or removal; the
	// new one of an addition.
	manifestKey := ""
	if oldContent != nil {
		manifestKey = oldContent.Name
	} else if newContent != nil {
		manifestKey = newContent.Name
	}
	report.addEntry(key, options.SuppressedKinds, subjectKind, options.OutputContext, diffs, changeType, structured, manifestKey)
}

func preHandleSecrets(old, new *manifest.MappingResult) (v1.Secret, v1.Secret, error, error) {
	var oldSecretDecodeErr, newSecretDecodeErr error
	var oldSecret, newSecret v1.Secret
	if old != nil {
		oldSecretDecodeErr = yaml.NewYAMLToJSONDecoder(bytes.NewBufferString(old.Content)).Decode(&oldSecret)
		if oldSecretDecodeErr != nil {
			old.Content = fmt.Sprintf("Error parsing old secret: %s", oldSecretDecodeErr)
		} else {
			// if we have a Secret containing `stringData`, apply the same
			// transformation that the apiserver would do with it (this protects
			// stringData keys from being overwritten down below)
			if len(oldSecret.StringData) > 0 && oldSecret.Data == nil {
				oldSecret.Data = make(map[string][]byte, len(oldSecret.StringData))
			}
			for k, v := range oldSecret.StringData {
				oldSecret.Data[k] = []byte(v)
			}
		}
	}
	if new != nil {
		newSecretDecodeErr = yaml.NewYAMLToJSONDecoder(bytes.NewBufferString(new.Content)).Decode(&newSecret)
		if newSecretDecodeErr != nil {
			new.Content = fmt.Sprintf("Error parsing new secret: %s", newSecretDecodeErr)
		} else {
			// same as above
			if len(newSecret.StringData) > 0 && newSecret.Data == nil {
				newSecret.Data = make(map[string][]byte, len(newSecret.StringData))
			}
			for k, v := range newSecret.StringData {
				newSecret.Data[k] = []byte(v)
			}
		}
	}
	return oldSecret, newSecret, oldSecretDecodeErr, newSecretDecodeErr
}

// onlyCoreSecrets drops the manifests that are not a Secret of the core API
// group, so that they are left as they are. Other API groups have a kind named
// Secret as well, such as secretsmanager.aws.upbound.io of Crossplane. Read as
// a core Secret, such a resource would lose its spec, and with it the changes.
func onlyCoreSecrets(old, new *manifest.MappingResult) (*manifest.MappingResult, *manifest.MappingResult) {
	if !isCoreSecret(old) {
		old = nil
	}
	if !isCoreSecret(new) {
		new = nil
	}
	return old, new
}

// isCoreSecret reports whether the manifest is a Secret of the core API group,
// whose apiVersion has no group. A manifest that cannot be read counts as one,
// so that its content is not printed.
func isCoreSecret(m *manifest.MappingResult) bool {
	if m == nil || m.Kind != kindSecret {
		return false
	}
	var typeMeta metav1.TypeMeta
	if err := yaml.NewYAMLToJSONDecoder(bytes.NewBufferString(m.Content)).Decode(&typeMeta); err != nil {
		return true
	}
	return !strings.Contains(typeMeta.APIVersion, "/")
}

// redactSecrets redacts secrets from the diff output.
func redactSecrets(old, new *manifest.MappingResult) {
	if (old != nil && old.Kind != kindSecret) || (new != nil && new.Kind != kindSecret) {
		return
	}
	old, new = onlyCoreSecrets(old, new)
	serializer := json.NewYAMLSerializer(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme)

	oldSecret, newSecret, oldSecretDecodeErr, newSecretDecodeErr := preHandleSecrets(old, new)

	if old != nil && oldSecretDecodeErr == nil {
		oldSecret.StringData = make(map[string]string, len(oldSecret.Data))
		for k, v := range oldSecret.Data {
			if new != nil && bytes.Equal(v, newSecret.Data[k]) {
				oldSecret.StringData[k] = fmt.Sprintf("REDACTED # (%d bytes)", len(v))
			} else {
				oldSecret.StringData[k] = fmt.Sprintf("-------- # (%d bytes)", len(v))
			}
		}
	}
	if new != nil && newSecretDecodeErr == nil {
		newSecret.StringData = make(map[string]string, len(newSecret.Data))
		for k, v := range newSecret.Data {
			if old != nil && bytes.Equal(v, oldSecret.Data[k]) {
				newSecret.StringData[k] = fmt.Sprintf("REDACTED # (%d bytes)", len(v))
			} else {
				newSecret.StringData[k] = fmt.Sprintf("++++++++ # (%d bytes)", len(v))
			}
		}
	}

	// remove Data field now that we are using StringData for serialization
	if old != nil && oldSecretDecodeErr == nil {
		oldSecretBuf := bytes.NewBuffer(nil)
		oldSecret.Data = nil
		if err := serializer.Encode(&oldSecret, oldSecretBuf); err != nil {
			new.Content = fmt.Sprintf("Error encoding new secret: %s", err)
		}
		old.Content = getComment(old.Content) + strings.Replace(strings.Replace(oldSecretBuf.String(), "stringData", "data", 1), "  creationTimestamp: null\n", "", 1)
		oldSecretBuf.Reset()
	}
	if new != nil && newSecretDecodeErr == nil {
		newSecretBuf := bytes.NewBuffer(nil)
		newSecret.Data = nil
		if err := serializer.Encode(&newSecret, newSecretBuf); err != nil {
			new.Content = fmt.Sprintf("Error encoding new secret: %s", err)
		}
		new.Content = getComment(new.Content) + strings.Replace(strings.Replace(newSecretBuf.String(), "stringData", "data", 1), "  creationTimestamp: null\n", "", 1)
		newSecretBuf.Reset()
	}
}

// decodeSecrets decodes secrets from the diff output.
func decodeSecrets(old, new *manifest.MappingResult) {
	if (old != nil && old.Kind != kindSecret) || (new != nil && new.Kind != kindSecret) {
		return
	}
	old, new = onlyCoreSecrets(old, new)
	serializer := json.NewYAMLSerializer(json.DefaultMetaFactory, scheme.Scheme, scheme.Scheme)

	oldSecret, newSecret, oldSecretDecodeErr, newSecretDecodeErr := preHandleSecrets(old, new)

	if old != nil && oldSecretDecodeErr == nil {
		oldSecret.StringData = make(map[string]string, len(oldSecret.Data))
		for k, v := range oldSecret.Data {
			oldSecret.StringData[k] = string(v)
		}
	}
	if new != nil && newSecretDecodeErr == nil {
		newSecret.StringData = make(map[string]string, len(newSecret.Data))
		for k, v := range newSecret.Data {
			newSecret.StringData[k] = string(v)
		}
	}

	// remove Data field now that we are using StringData for serialization
	if old != nil && oldSecretDecodeErr == nil {
		oldSecretBuf := bytes.NewBuffer(nil)
		oldSecret.Data = nil
		if err := serializer.Encode(&oldSecret, oldSecretBuf); err != nil {
			new.Content = fmt.Sprintf("Error encoding new secret: %s", err)
		}
		old.Content = getComment(old.Content) + strings.Replace(oldSecretBuf.String(), "  creationTimestamp: null\n", "", 1)
		oldSecretBuf.Reset()
	}
	if new != nil && newSecretDecodeErr == nil {
		newSecretBuf := bytes.NewBuffer(nil)
		newSecret.Data = nil
		if err := serializer.Encode(&newSecret, newSecretBuf); err != nil {
			new.Content = fmt.Sprintf("Error encoding new secret: %s", err)
		}
		new.Content = getComment(new.Content) + strings.Replace(newSecretBuf.String(), "  creationTimestamp: null\n", "", 1)
		newSecretBuf.Reset()
	}
}

// return the first line of a string if its a comment.
// This gives as the # Source: lines from the rendering
func getComment(s string) string {
	i := strings.Index(s, "\n")
	if i < 0 || !strings.HasPrefix(s, "#") {
		return ""
	}
	return s[:i+1]
}

// Releases reindex the content  based on the template names and pass it to Manifests
func Releases(oldIndex, newIndex map[string]*manifest.MappingResult, options *Options, to io.Writer) bool {
	oldIndex = reIndexForRelease(oldIndex)
	newIndex = reIndexForRelease(newIndex)
	return Manifests(oldIndex, newIndex, options, to)
}

func diffMappingResults(oldContent *manifest.MappingResult, newContent *manifest.MappingResult, stripTrailingCR bool) []difflib.DiffRecord {
	return diffStrings(oldContent.Content, newContent.Content, stripTrailingCR)
}

func diffStrings(before, after string, stripTrailingCR bool) []difflib.DiffRecord {
	return diffLines(split(before, stripTrailingCR), split(after, stripTrailingCR))
}

func split(value string, stripTrailingCR bool) []string {
	const sep = "\n"
	split := strings.Split(value, sep)
	if !stripTrailingCR {
		return split
	}
	var stripped []string
	for _, s := range split {
		stripped = append(stripped, strings.TrimSuffix(s, "\r"))
	}
	return stripped
}

func printDiffRecords(suppressedKinds []string, kind string, context int, diffs []difflib.DiffRecord, to io.Writer) {
	for _, ckind := range suppressedKinds {
		if ckind == kind {
			str := fmt.Sprintf("+ Changes suppressed on sensitive content of type %s\n", kind)
			_, _ = fmt.Fprint(to, ansi.Color(str, "yellow"))
			return
		}
	}

	if context >= 0 {
		distances := calculateDistances(diffs)
		omitting := false
		for i, diff := range diffs {
			if distances[i] > context {
				if !omitting {
					_, _ = fmt.Fprintln(to, "...")
					omitting = true
				}
			} else {
				omitting = false
				printDiffRecord(diff, to)
			}
		}
	} else {
		for _, diff := range diffs {
			printDiffRecord(diff, to)
		}
	}
}

func printDiffRecord(diff difflib.DiffRecord, to io.Writer) {
	text := diff.Payload

	switch diff.Delta {
	case difflib.RightOnly:
		_, _ = fmt.Fprintf(to, "%s\n", ansi.Color("+ "+text, "green"))
	case difflib.LeftOnly:
		_, _ = fmt.Fprintf(to, "%s\n", ansi.Color("- "+text, "red"))
	case difflib.Common:
		if text == "" {
			_, _ = fmt.Fprintln(to)
		} else {
			_, _ = fmt.Fprintf(to, "%s\n", "  "+text)
		}
	}
}

// Calculate distance of every diff-line to the closest change
func calculateDistances(diffs []difflib.DiffRecord) map[int]int {
	distances := map[int]int{}

	// Iterate forwards through diffs, set 'distance' based on closest 'change' before this line
	change := -1
	for i, diff := range diffs {
		if diff.Delta != difflib.Common {
			change = i
		}
		distance := math.MaxInt32
		if change != -1 {
			distance = i - change
		}
		distances[i] = distance
	}

	// Iterate backwards through diffs, reduce 'distance' based on closest 'change' after this line
	change = -1
	for i := len(diffs) - 1; i >= 0; i-- {
		diff := diffs[i]
		if diff.Delta != difflib.Common {
			change = i
		}
		if change != -1 {
			distance := change - i
			if distance < distances[i] {
				distances[i] = distance
			}
		}
	}

	return distances
}

// reIndexForRelease based on template names
func reIndexForRelease(index map[string]*manifest.MappingResult) map[string]*manifest.MappingResult {
	// sort the index to iterate map in the same order
	var keys []string
	for key := range index {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	// holds number of object in a single file
	count := make(map[string]int)

	newIndex := make(map[string]*manifest.MappingResult)

	for key := range keys {
		str := strings.Replace(strings.Split(index[keys[key]].Content, "\n")[0], "# Source: ", "", 1)

		if _, ok := newIndex[str]; ok {
			count[str]++
			str += fmt.Sprintf(" %d", count[str])
			newIndex[str] = index[keys[key]]
		} else {
			newIndex[str] = index[keys[key]]
			count[str]++
		}
	}
	return newIndex
}

func sortedKeys(manifests map[string]*manifest.MappingResult) []string {
	var keys []string

	for key := range manifests {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
