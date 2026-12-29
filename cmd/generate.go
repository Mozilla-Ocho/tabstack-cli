package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Mozilla-Ocho/tabstack-cli/internal/client"
)

// maxInstructionsLen mirrors the server-side cap on the instructions field. We
// validate locally so an over-length prompt fails fast with a clear message
// rather than coming back as an opaque API 400.
const maxInstructionsLen = 20000

// newGenerateCmd is the parent for the /generate/* endpoints. Right now that is
// just generate/json, but the grouping keeps the tree consistent with the docs
// and leaves room for future generate methods.
func newGenerateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "generate",
		Short:   "Fetch a URL and transform its content with AI",
		Example: "  tabstack generate json https://example.com \\\n    --instructions \"summarise in three bullets\" --schema '{\"type\":\"object\"}'",
	}
	cmd.AddCommand(newGenerateJSONCmd())
	return cmd
}

func newGenerateJSONCmd() *cobra.Command {
	var (
		instructions string
		schema       string
		schemaName   string
		storage      string
		effort       string
		geo          string
		nocache      bool
		provenance   bool
	)

	cmd := &cobra.Command{
		Use:   "json <url>",
		Short: "Transform a URL's content into structured JSON",
		Long: "Fetch a URL, extract its content, then transform it with AI per your\n" +
			"instructions into the shape described by a JSON schema.\n\n" +
			"--instructions and --schema accept a literal string, @file, or - for\n" +
			"stdin (only one may read stdin per invocation). Alternatively reference a\n" +
			"schema you pulled with `tabstack schema pull` via --schema-name.",
		Example: "  # Transform a page into a shape you describe\n  tabstack generate json https://example.com \\\n    --instructions \"summarise this page in three bullet points\" \\\n    --schema '{\"type\":\"object\",\"properties\":{\"bullets\":{\"type\":\"array\",\"items\":{\"type\":\"string\"}}}}'\n\n  # Long instructions from a file, schema from the library\n  tabstack generate json https://example.com \\\n    --instructions @prompt.txt --schema-name news-article",
		Args:    exactArgsNamed("<url>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validURL(args[0]); err != nil {
				return withCode(2, err)
			}
			if instructions == "-" && schema == "-" {
				return withCode(2, fmt.Errorf(
					"only one flag can read stdin, but --schema and --instructions both got -; "+
						"pass one as a literal string or @file",
				))
			}
			instr, err := readInput(instructions, "--instructions")
			if err != nil {
				return withCode(2, err)
			}
			if instr == "" {
				return withCode(2, fmt.Errorf("the --instructions flag is required"))
			}
			if err := checkLen("instructions", instr, maxInstructionsLen); err != nil {
				return err
			}

			schemaJSON, err := resolveSchemaArg(schema, schemaName, storage)
			if err != nil {
				return err
			}

			if err := validFetchFlags(effort, geo); err != nil {
				return withCode(2, err)
			}

			req := client.GenerateJSONRequest{
				Instructions: instr,
				JSONSchema:   schemaJSON,
				URL:          args[0],
				Effort:       client.Effort(effort),
				GeoTarget:    geoTarget(geo),
				NoCache:      nocache,
			}

			out, src, err := rootApp.client.GenerateJSON(cmd.Context(), req)
			if err != nil {
				return classifyError(err)
			}
			if err := rootApp.renderer.PrintJSON(out); err != nil {
				return err
			}
			if provenance {
				printProvenance(rootApp.renderer, src)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&instructions, "instructions", "", "transform instructions: literal, @file, or - (required)")
	f.StringVar(&schema, "schema", "", "output JSON schema: literal, @file, or - for stdin")
	f.StringVar(&schemaName, "schema-name", "", "name of a pulled schema to use (see `tabstack schema pull`)")
	f.StringVar(&storage, "storage", "", "schema store directory for --schema-name (default: config dir)")
	f.StringVar(&effort, "effort", "", "fetch effort: min|standard|max")
	_ = cmd.RegisterFlagCompletionFunc("effort", fixedCompletions("min", "standard", "max"))
	f.StringVar(&geo, "geo", "", "geotarget country code (ISO 3166-1 alpha-2, e.g. GB)")
	addNoCacheFlag(f, &nocache)
	addProvenanceFlag(f, &provenance)
	_ = cmd.RegisterFlagCompletionFunc("schema-name", completeLocalSchemaNames)

	return cmd
}
