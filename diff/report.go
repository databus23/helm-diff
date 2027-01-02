package diff

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"text/template"

	"github.com/aryann/difflib"
	"github.com/gonvenience/ytbx"
	"github.com/homeport/dyff/pkg/dyff"
	"github.com/mgutz/ansi"

	"github.com/databus23/helm-diff/v3/manifest"
)

// Report to store report data and format
type Report struct {
	format      ReportFormat
	Entries     []ReportEntry
	mode        string
	findRenames float32
	// outputContext is the --context setting: the number of unchanged lines
	// the output shows around a change, -1 for all of them. The entries carry
	// it as well, except for the ownership changes, which have no context.
	outputContext int
	// diffToolCommand is the external diff tool command, resolved once when
	// the report is generated (Options.configuredDiffToolCommand); it is empty
	// when the built-in renderers are in use. Printing never re-reads the
	// process environment.
	diffToolCommand string
	// immutableWarnings name the resources whose change touches a field that
	// Kubernetes does not allow to change; they are printed to stderr so that
	// the selected output format stays as it is.
	immutableWarnings []string
}

// ReportEntry to store changes between releases
type ReportEntry struct {
	Key             string
	SuppressedKinds []string
	Kind            string
	Context         int
	Diffs           []difflib.DiffRecord
	ChangeType      string
	Structured      *StructuredEntry

	// manifestKey is the resource identity (namespace, name, kind and API)
	// of the diffed resource, as built by manifest.Parse. It differs from
	// Key when resources are matched by something other than that identity,
	// as `helm diff release` matches them by template source path. The
	// template and JSON printers report the resource identity, so they read
	// it from this field and fall back to Key.
	manifestKey string
}

// ReportFormat to the context to make a changes report
type ReportFormat struct {
	output       func(r *Report, to io.Writer)
	changestyles map[string]ChangeStyle
}

// ChangeStyle for styling the report
type ChangeStyle struct {
	color   string
	message string
}

// ReportTemplateSpec for common template spec
type ReportTemplateSpec struct {
	Namespace string
	Name      string
	Kind      string
	API       string
	Change    string
}

// setupReportFormat: process output argument.
func (r *Report) setupReportFormat(format string) {
	r.mode = format
	switch format {
	case outputFormatDiff:
		setupDiffReport(r)
	case outputFormatSimple:
		setupSimpleReport(r)
	case outputFormatTemplate:
		setupTemplateReport(r)
	case outputFormatJSON:
		setupJSONReport(r)
	case outputFormatStructured:
		setupStructuredReport(r)
	case outputFormatDyff:
		setupDyffReport(r)
	default:
		// Unknown formats fall back to the default output (pre-existing behavior).
		setupDiffReport(r)
	}
}

func setupDyffReport(r *Report) {
	r.format.output = printDyffReport
	// The entries dyff is not given are named after its report, with the same
	// header the diff output prints for them.
	r.format.changestyles = diffChangeStyles()
}

// dyffShows reports whether an entry is handed to dyff for comparison. An
// entry of a kind hidden by --suppress is left out, so that dyff never sees
// its content. So is an entry without diff records: it would only yield an
// empty document, which dyff drops. printDyffReport names both after the
// report instead.
func dyffShows(entry ReportEntry) bool {
	return !containsKind(entry.SuppressedKinds, entry.Kind) && len(entry.Diffs) > 0
}

// writeManifestSides reconstructs both documents from the report after
// secret redaction and line suppression. Callers check kind suppression first.
func (entry ReportEntry) writeManifestSides(before, after io.StringWriter) {
	for _, record := range entry.Diffs {
		line := record.Payload + "\n"
		switch record.Delta {
		case difflib.Common:
			_, _ = before.WriteString(line)
			_, _ = after.WriteString(line)
		case difflib.LeftOnly:
			_, _ = before.WriteString(line)
		case difflib.RightOnly:
			_, _ = after.WriteString(line)
		}
	}
}

func printDyffReport(r *Report, to io.Writer) {
	currentFile, _ := os.CreateTemp("", "existing-values")
	defer func() {
		_ = os.Remove(currentFile.Name())
	}()
	newFile, _ := os.CreateTemp("", "new-values")
	defer func() {
		_ = os.Remove(newFile.Name())
	}()

	var hidden []ReportEntry
	for _, entry := range r.Entries {
		if !dyffShows(entry) {
			hidden = append(hidden, entry)
			continue
		}
		_, _ = currentFile.WriteString("---\n")
		_, _ = newFile.WriteString("---\n")
		entry.writeManifestSides(currentFile, newFile)
	}
	_ = currentFile.Close()
	_ = newFile.Close()

	currentInputFile, newInputFile, _ := ytbx.LoadFiles(currentFile.Name(), newFile.Name())

	var compareOptions []dyff.CompareOption
	compareOptions = append(compareOptions,
		dyff.IgnoreWhitespaceChanges(true),
		dyff.KubernetesEntityDetection(true),
	)
	if r.findRenames > 0 {
		compareOptions = append(compareOptions, dyff.DetectRenames(true))
	}
	report, _ := dyff.CompareInputFiles(currentInputFile, newInputFile, compareOptions...)
	reportWriter := &dyff.HumanReport{
		Report:                report,
		OmitHeader:            true,
		MinorChangeThreshold:  0.1,
		MultilineContextLines: multilineContextLines(r.outputContext),
	}
	// dyff only prints the per-document root description when it compares
	// more than one document, so a report with a single changed resource
	// would come out without any resource identity. Print the report key of
	// that resource instead, like the other output formats do.
	if key := singleChangedEntryKey(r.Entries); key != "" {
		_, _ = fmt.Fprintln(to, key)
	}
	_ = reportWriter.WriteReport(to)
	// Report the changes dyff was not given, so that a hidden change is not
	// mistaken for the absence of a change.
	for _, entry := range hidden {
		r.printEntry(entry, to)
	}
}

// singleChangedEntryKey returns the resource identity that dyff would omit:
// the key of the only entry it shows. dyff prints the per-document root
// description only when it compares more than one document, so a report with
// a single shown resource would come out without any resource identity, unlike
// the other output formats. It returns an empty string when no entry or more
// than one entry is shown: printDyffReport names the entries dyff does not
// show after the report, and with several shown resources dyff names each
// document itself.
func singleChangedEntryKey(entries []ReportEntry) string {
	var single *ReportEntry
	for i := range entries {
		if !dyffShows(entries[i]) {
			continue
		}
		if single != nil {
			return ""
		}
		single = &entries[i]
	}
	if single == nil {
		return ""
	}
	return single.Key
}

// multilineContextLines returns the number of unchanged lines dyff shows
// around a change inside a multiline value, which is what --context asks
// for. dyff shows none unless given a positive number and has no setting for
// all of them, so the default of --context, which shows all unchanged lines
// in the diff output, leaves the dyff output as it is, as does 0.
func multilineContextLines(context int) int {
	if context > 0 {
		return context
	}
	return 0
}

// addEntry: stores diff changes. manifestKey is the resource identity of
// the diffed resource; it is empty for entries that are not tied to one
// resource, such as ownership changes.
func (r *Report) addEntry(key string, suppressedKinds []string, kind string, context int, diffs []difflib.DiffRecord, changeType string, structured *StructuredEntry, manifestKey string) {
	entry := ReportEntry{
		key,
		suppressedKinds,
		kind,
		context,
		diffs,
		changeType,
		structured,
		manifestKey,
	}
	r.Entries = append(r.Entries, entry)
}

// print: prints entries added to the report.
func (r *Report) print(to io.Writer) {
	r.format.output(r, to)
}

// clean: needed for testing
func (r *Report) clean() {
	r.Entries = nil
}

// setup report for default output: diff
func setupDiffReport(r *Report) {
	r.format.output = printDiffReport
	r.format.changestyles = diffChangeStyles()
}

// diffChangeStyles returns the change styles of the outputs that report an
// entry with a message: the resource key, colored like the change and
// followed by the message, introduces its diff records.
func diffChangeStyles() map[string]ChangeStyle {
	return map[string]ChangeStyle{
		changeTypeAdd:              {color: "green", message: "has been added:"},
		changeTypeRemove:           {color: "red", message: "has been removed:"},
		changeTypeModify:           {color: "yellow", message: "has changed:"},
		changeTypeOwnership:        {color: "magenta", message: "changed ownership:"},
		changeTypeModifySuppressed: {color: "blue+h", message: "has changed, but diff is empty after suppression."},
	}
}

// print report for default output: diff
func printDiffReport(r *Report, to io.Writer) {
	for _, entry := range r.Entries {
		r.printEntry(entry, to)
	}
}

// printEntry reports an entry the way the diff output does: the resource key
// with the message of its change type, followed by its diff records. An entry
// of a kind hidden by --suppress is reduced to the suppression notice.
func (r *Report) printEntry(entry ReportEntry, to io.Writer) {
	style := r.format.changestyles[entry.ChangeType]
	_, _ = fmt.Fprintf(to, ansi.Color("%s %s", style.color)+"\n", entry.Key, style.message)
	printDiffRecords(entry.SuppressedKinds, entry.Kind, entry.Context, entry.Diffs, to)
}

// setup report for simple output.
func setupSimpleReport(r *Report) {
	r.format.output = printSimpleReport
	r.format.changestyles = make(map[string]ChangeStyle)
	r.format.changestyles[changeTypeAdd] = ChangeStyle{color: "green", message: "to be added."}
	r.format.changestyles[changeTypeRemove] = ChangeStyle{color: "red", message: "to be removed."}
	r.format.changestyles[changeTypeModify] = ChangeStyle{color: "yellow", message: "to be changed."}
	r.format.changestyles[changeTypeOwnership] = ChangeStyle{color: "magenta", message: "to change ownership."}
	r.format.changestyles[changeTypeModifySuppressed] = ChangeStyle{color: "blue+h", message: "has changed, but diff is empty after suppression."}
}

// print report for simple output
func printSimpleReport(r *Report, to io.Writer) {
	summary := map[string]int{
		changeTypeAdd:              0,
		changeTypeRemove:           0,
		changeTypeModify:           0,
		changeTypeOwnership:        0,
		changeTypeModifySuppressed: 0,
	}
	for _, entry := range r.Entries {
		_, _ = fmt.Fprintf(to, ansi.Color("%s %s", r.format.changestyles[entry.ChangeType].color)+"\n",
			entry.Key,
			r.format.changestyles[entry.ChangeType].message,
		)
		summary[entry.ChangeType]++
	}
	// A modification whose changed lines are all hidden by
	// --suppress-output-line-regex still changes the resource, so it counts
	// as a change like any other.
	changes := summary[changeTypeModify] + summary[changeTypeModifySuppressed]
	_, _ = fmt.Fprintf(to, "Plan: %d to add, %d to change, %d to destroy, %d to change ownership.\n",
		summary[changeTypeAdd], changes, summary[changeTypeRemove], summary[changeTypeOwnership])
}

func newTemplate(name string) *template.Template {
	// Prepare template functions
	funcsMap := template.FuncMap{
		"last": func(x int, a interface{}) bool {
			return x == reflect.ValueOf(a).Len()-1
		},
	}

	return template.New(name).Funcs(funcsMap)
}

// setup report for json output
func setupJSONReport(r *Report) {
	t, err := newTemplate("entries").Parse(defaultTemplateReport)
	if err != nil {
		log.Fatalf("Error loading default template: %v", err)
	}

	r.format.output = templateReportPrinter(t)
	r.format.changestyles = make(map[string]ChangeStyle)
	r.format.changestyles[changeTypeAdd] = ChangeStyle{color: "green", message: ""}
	r.format.changestyles[changeTypeRemove] = ChangeStyle{color: "red", message: ""}
	r.format.changestyles[changeTypeModify] = ChangeStyle{color: "yellow", message: ""}
	r.format.changestyles[changeTypeOwnership] = ChangeStyle{color: "magenta", message: ""}
	r.format.changestyles[changeTypeModifySuppressed] = ChangeStyle{color: "blue+h", message: ""}
}

// setup report for template output
func setupTemplateReport(r *Report) {
	var tpl *template.Template

	{
		tplFile, present := os.LookupEnv("HELM_DIFF_TPL")
		if present {
			t, err := newTemplate(filepath.Base(tplFile)).ParseFiles(tplFile)
			if err != nil {
				fmt.Println(err)
				log.Fatalf("Error loading custom template")
			}
			tpl = t
		} else {
			// Render
			t, err := newTemplate("entries").Parse(defaultTemplateReport)
			if err != nil {
				log.Fatalf("Error loading default template")
			}
			tpl = t
		}
	}

	r.format.output = templateReportPrinter(tpl)
	r.format.changestyles = make(map[string]ChangeStyle)
	r.format.changestyles[changeTypeAdd] = ChangeStyle{color: "green", message: ""}
	r.format.changestyles[changeTypeRemove] = ChangeStyle{color: "red", message: ""}
	r.format.changestyles[changeTypeModify] = ChangeStyle{color: "yellow", message: ""}
	r.format.changestyles[changeTypeOwnership] = ChangeStyle{color: "magenta", message: ""}
	r.format.changestyles[changeTypeModifySuppressed] = ChangeStyle{color: "blue+h", message: ""}
}

func setupStructuredReport(r *Report) {
	r.format.output = printStructuredReport
}

func printStructuredReport(r *Report, to io.Writer) {
	entries := make([]StructuredEntry, 0, len(r.Entries))
	for _, entry := range r.Entries {
		if entry.Structured != nil {
			structuredCopy := *entry.Structured
			if structuredCopy.ChangeType == "" {
				structuredCopy.ChangeType = entry.ChangeType
			}
			entries = append(entries, structuredCopy)
			continue
		}
		entries = append(entries, StructuredEntry{
			Name:       entry.Key,
			ChangeType: entry.ChangeType,
		})
	}
	encoder := json.NewEncoder(to)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(entries); err != nil {
		log.Printf("Error encoding structured diff output: %v\n", err)
	}
}

// This function reverts parsedMetadata.String()
// The name is not limited to DNS subdomain characters: RBAC objects, for
// example, may be named system:auth-delegator.
func (t *ReportTemplateSpec) loadFromKey(key string) error {
	pattern := regexp.MustCompile(`(?P<namespace>[a-z0-9-]+), (?P<name>[^,]+), (?P<kind>\w+) \((?P<api>[^)]+)\)`)
	matches := pattern.FindStringSubmatch(key)
	if len(matches) > 1 {
		t.Namespace = matches[1]
		t.Name = matches[2]
		t.Kind = matches[3]
		t.API = matches[4]
		return nil
	}
	return errors.New("key string didn't match regexp")
}

// Keep template entries comparable for templates that use eq. Calculate
// field changes only when a template actually requests ChangePaths.
type templateEntry struct {
	ReportTemplateSpec
	source *ReportEntry
}

func (t templateEntry) String() string {
	return fmt.Sprint(t.ReportTemplateSpec)
}

func (t templateEntry) ChangePaths() []string {
	entry := t.source
	if entry.ChangeType != changeTypeModify || containsKind(entry.SuppressedKinds, entry.Kind) {
		return nil
	}

	var before, after strings.Builder
	entry.writeManifestSides(&before, &after)
	structured, err := buildStructuredEntry(entry.Key, entry.ChangeType, entry.Kind, nil,
		&manifest.MappingResult{Content: before.String()},
		&manifest.MappingResult{Content: after.String()})
	if err != nil {
		// Suppressing lines can leave invalid YAML. Keep the resource in
		// the report without falling back to the unfiltered manifests.
		return nil
	}
	paths := make([]string, 0, len(structured.Changes))
	for _, change := range structured.Changes {
		paths = append(paths, formatPath([]string{change.Path, change.Field}))
	}
	return paths
}

func templateReportPrinter(t *template.Template) func(r *Report, to io.Writer) {
	return func(r *Report, to io.Writer) {
		var templateDataArray []templateEntry

		for i := range r.Entries {
			entry := &r.Entries[i]
			key := entry.manifestKey
			if key == "" {
				key = entry.Key
			}
			templateData := templateEntry{source: entry}
			err := templateData.loadFromKey(key)
			if err != nil {
				log.Println("error processing report entry")
			} else {
				templateData.Change = entry.ChangeType
				templateDataArray = append(templateDataArray, templateData)
			}
		}

		_ = t.Execute(to, templateDataArray)
		_, _ = to.Write([]byte("\n"))
	}
}
