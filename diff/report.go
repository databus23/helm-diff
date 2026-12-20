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
	"text/template"

	"github.com/aryann/difflib"
	"github.com/gonvenience/ytbx"
	"github.com/homeport/dyff/pkg/dyff"
	"github.com/mgutz/ansi"
)

// Report to store report data and format
type Report struct {
	format      ReportFormat
	Entries     []ReportEntry
	mode        string
	findRenames float32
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

	var suppressed []ReportEntry
	for _, entry := range r.Entries {
		_, _ = currentFile.WriteString("---\n")
		_, _ = newFile.WriteString("---\n")
		if containsKind(entry.SuppressedKinds, entry.Kind) {
			// Like the other outputs, do not show the content of a kind that
			// --suppress hides: dyff drops the empty document.
			suppressed = append(suppressed, entry)
			continue
		}
		for _, record := range entry.Diffs {
			switch record.Delta {
			case difflib.Common:
				_, _ = currentFile.WriteString(record.Payload + "\n")
				_, _ = newFile.WriteString(record.Payload + "\n")
			case difflib.LeftOnly:
				_, _ = currentFile.WriteString(record.Payload + "\n")
			case difflib.RightOnly:
				_, _ = newFile.WriteString(record.Payload + "\n")
			}
		}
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
		Report:               report,
		OmitHeader:           true,
		MinorChangeThreshold: 0.1,
	}
	// dyff only prints the per-document root description when it compares
	// more than one document, so a report with a single changed resource
	// would come out without any resource identity. Print the report key of
	// that resource instead, like the other output formats do.
	if key := singleChangedEntryKey(r.Entries); key != "" {
		_, _ = fmt.Fprintln(to, key)
	}
	_ = reportWriter.WriteReport(to)
	for _, entry := range suppressed {
		_, _ = fmt.Fprintln(to, entry.Key)
		printDiffRecords(entry.SuppressedKinds, entry.Kind, entry.Context, entry.Diffs, to)
	}
}

// singleChangedEntryKey returns the resource identity that dyff would omit:
// the key of the only entry carrying diff records. Entries without diff
// records (fully suppressed changes) only produce empty documents, which dyff
// drops, so they do not turn the comparison into a multi-document one. When
// no entry has diff records, the key of a sole entry is returned so that a
// fully suppressed change still names its resource like the other reporters
// do. It returns an empty string whenever more than one entry carries diffs,
// because dyff prints the root description for each document in that case.
// Entries of a kind hidden by --suppress are left out: dyff does not see their
// content, and printDyffReport names them after the report.
func singleChangedEntryKey(entries []ReportEntry) string {
	var single *ReportEntry
	var unsuppressed []ReportEntry
	for _, entry := range entries {
		if !containsKind(entry.SuppressedKinds, entry.Kind) {
			unsuppressed = append(unsuppressed, entry)
		}
	}
	entries = unsuppressed
	for i := range entries {
		if len(entries[i].Diffs) == 0 {
			continue
		}
		if single != nil {
			return ""
		}
		single = &entries[i]
	}
	if single != nil {
		return single.Key
	}
	if len(entries) == 1 {
		return entries[0].Key
	}
	return ""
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
	r.format.changestyles = make(map[string]ChangeStyle)
	r.format.changestyles[changeTypeAdd] = ChangeStyle{color: "green", message: "has been added:"}
	r.format.changestyles[changeTypeRemove] = ChangeStyle{color: "red", message: "has been removed:"}
	r.format.changestyles[changeTypeModify] = ChangeStyle{color: "yellow", message: "has changed:"}
	r.format.changestyles[changeTypeOwnership] = ChangeStyle{color: "magenta", message: "changed ownership:"}
	r.format.changestyles[changeTypeModifySuppressed] = ChangeStyle{color: "blue+h", message: "has changed, but diff is empty after suppression."}
}

// print report for default output: diff
func printDiffReport(r *Report, to io.Writer) {
	for _, entry := range r.Entries {
		_, _ = fmt.Fprintf(
			to,
			ansi.Color("%s %s", r.format.changestyles[entry.ChangeType].color)+"\n",
			entry.Key,
			r.format.changestyles[entry.ChangeType].message,
		)
		printDiffRecords(entry.SuppressedKinds, entry.Kind, entry.Context, entry.Diffs, to)
	}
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
	_, _ = fmt.Fprintf(to, "Plan: %d to add, %d to change, %d to destroy, %d to change ownership.\n", summary[changeTypeAdd], summary[changeTypeModify], summary[changeTypeRemove], summary[changeTypeOwnership])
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

// report with template output will only have access to ReportTemplateSpec.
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

// load and print report for template output
func templateReportPrinter(t *template.Template) func(r *Report, to io.Writer) {
	return func(r *Report, to io.Writer) {
		var templateDataArray []ReportTemplateSpec

		for _, entry := range r.Entries {
			key := entry.manifestKey
			if key == "" {
				key = entry.Key
			}
			templateData := ReportTemplateSpec{}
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
