/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cli

import (
	_ "embed"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	modelcatalog "github.com/defilantech/llmkube/catalog"
)

type Catalog struct {
	Version string           `yaml:"version"`
	Models  map[string]Model `yaml:"models"`
}

type CatalogGPU struct {
	Count              int32  `yaml:"count"`
	TensorParallelSize *int32 `yaml:"tensor_parallel_size"`
}

type CatalogParsers struct {
	ToolCall  string `yaml:"tool_call"`
	Reasoning string `yaml:"reasoning"`
}

type CatalogValidation struct {
	Hardware string `yaml:"hardware"`
	LLMKube  string `yaml:"llmkube"`
}

type Model struct {
	Name         string       `yaml:"name"`
	Description  string       `yaml:"description"`
	Size         string       `yaml:"size"`
	Quantization string       `yaml:"quantization"`
	Source       string       `yaml:"source"`
	ContextSize  int          `yaml:"context_size"`
	GPULayers    int32        `yaml:"gpu_layers"`
	UseCases     []string     `yaml:"use_cases"`
	Resources    ResourceSpec `yaml:"resources"`
	VRAMEstimate string       `yaml:"vram_estimate"`
	Tags         []string     `yaml:"tags"`
	Homepage     string       `yaml:"homepage"`
	Notes        string       `yaml:"notes,omitempty"`

	Runtime         string             `yaml:"runtime"`
	Files           []string           `yaml:"files"`
	GPU             *CatalogGPU        `yaml:"gpu"`
	ServedModelName string             `yaml:"served_model_name"`
	Parsers         *CatalogParsers    `yaml:"parsers"`
	ExtraArgs       []string           `yaml:"extra_args"`
	Validated       *CatalogValidation `yaml:"validated"`
}

func (m *Model) UnmarshalYAML(node *yaml.Node) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("catalog entry at line %d: %w", node.Line, err)
		}
	}()
	type plainModel Model
	var decoded plainModel
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*m = Model(decoded)
	if m.Runtime == "" {
		m.Runtime = "llamacpp"
	}
	switch m.Runtime {
	case "llamacpp":
		if m.Parsers != nil || m.ServedModelName != "" || (m.GPU != nil && m.GPU.TensorParallelSize != nil) {
			return fmt.Errorf("llamacpp catalog entry cannot set parsers, served_model_name or tensor_parallel_size")
		}
	case "vllm", "sglang":
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == "gpu_layers" {
				return fmt.Errorf("gpu_layers is only supported by llamacpp")
			}
		}
		if len(m.Files) == 0 {
			return fmt.Errorf("%s catalog entry requires files", m.Runtime)
		}
		if m.GPU == nil {
			return fmt.Errorf("%s catalog entry requires gpu with count >= 1", m.Runtime)
		}
	default:
		return fmt.Errorf("unsupported catalog runtime %q", m.Runtime)
	}
	if m.GPU != nil {
		if m.GPU.Count < 1 {
			return fmt.Errorf("catalog gpu.count must be positive")
		}
		if tp := m.GPU.TensorParallelSize; tp != nil && (*tp < 1 || *tp > m.GPU.Count) {
			return fmt.Errorf("catalog tensor_parallel_size must be between 1 and gpu.count")
		}
	}
	return nil
}

func (m *Model) modelFormat() string {
	if m.Runtime == "vllm" || m.Runtime == "sglang" {
		return "safetensors"
	}
	return "gguf"
}

type ResourceSpec struct {
	CPU       string `yaml:"cpu"`
	Memory    string `yaml:"memory"`
	GPUMemory string `yaml:"gpu_memory"`
}

var catalogInstance *Catalog

func LoadCatalog() (*Catalog, error) {
	if catalogInstance != nil {
		return catalogInstance, nil
	}

	var catalog Catalog
	if err := yaml.Unmarshal(modelcatalog.CatalogYAML, &catalog); err != nil {
		return nil, fmt.Errorf("failed to parse catalog: %w", err)
	}

	catalogInstance = &catalog
	return catalogInstance, nil
}

func GetModel(modelID string) (*Model, error) {
	catalog, err := LoadCatalog()
	if err != nil {
		return nil, err
	}

	model, exists := catalog.Models[modelID]
	if !exists {
		return nil, fmt.Errorf("model '%s' not found in catalog", modelID)
	}

	return &model, nil
}

func NewCatalogCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "Manage and browse the model catalog",
		Long: `Browse pre-configured LLM models in the catalog.

The catalog contains battle-tested models with optimized settings for
various use cases. Deploy any model with a single command.

Examples:
  # List all available models
  llmkube catalog list

  # Show detailed info about a model
  llmkube catalog info llama-3.1-8b

  # Filter by tags
  llmkube catalog list --tag code
`,
	}

	cmd.AddCommand(NewCatalogListCommand())
	cmd.AddCommand(NewCatalogInfoCommand())

	return cmd
}

func NewCatalogListCommand() *cobra.Command {
	var tagFilter string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List all models in the catalog",
		Long: `List all pre-configured models in the catalog with their key specifications.

Examples:
  # List all models
  llmkube catalog list

  # Filter by tag
  llmkube catalog list --tag code
  llmkube catalog list --tag recommended
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCatalogList(tagFilter)
		},
	}

	cmd.Flags().StringVar(&tagFilter, "tag", "", "Filter models by tag (e.g., code, small, recommended)")

	return cmd
}

func NewCatalogInfoCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "info MODEL_ID",
		Short: "Show detailed information about a catalog model",
		Long: `Display detailed information about a specific model in the catalog.

Examples:
  llmkube catalog info llama-3.1-8b
  llmkube catalog info qwen-2.5-coder-7b
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCatalogInfo(args[0])
		},
	}

	return cmd
}

func runCatalogList(tagFilter string) error {
	catalog, err := LoadCatalog()
	if err != nil {
		return err
	}

	modelIDs := make([]string, 0, len(catalog.Models))
	for id := range catalog.Models {
		modelIDs = append(modelIDs, id)
	}
	sort.Strings(modelIDs)

	filteredIDs := []string{}
	if tagFilter != "" {
		for _, id := range modelIDs {
			model := catalog.Models[id]
			if containsTag(model.Tags, tagFilter) {
				filteredIDs = append(filteredIDs, id)
			}
		}
		if len(filteredIDs) == 0 {
			fmt.Printf("No models found with tag '%s'\n", tagFilter)
			return nil
		}
		modelIDs = filteredIDs
	}

	fmt.Printf("\n📚 LLMKube Model Catalog (v%s)\n", catalog.Version)
	if tagFilter != "" {
		fmt.Printf("Filter: tag=%s\n", tagFilter)
	}
	fmt.Printf("═══════════════════════════════════════════════════════════════════════\n\n")

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tNAME\tRUNTIME\tSIZE\tQUANT\tUSE CASE\tVRAM")
	_, _ = fmt.Fprintln(w, "──\t────\t───────\t────\t─────\t────────\t────")

	for _, id := range modelIDs {
		model := catalog.Models[id]
		useCase := "General"
		if len(model.UseCases) > 0 {
			useCase = formatUseCase(model.UseCases[0])
		}

		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			id,
			truncate(model.Name, 30),
			model.Runtime,
			model.Size,
			model.Quantization,
			truncate(useCase, 20),
			model.VRAMEstimate,
		)
	}

	_ = w.Flush()

	fmt.Printf("\n💡 To deploy: llmkube deploy <MODEL_ID> --gpu\n")
	fmt.Printf("💡 For details: llmkube catalog info <MODEL_ID>\n\n")

	return nil
}

func runCatalogInfo(modelID string) error {
	model, err := GetModel(modelID)
	if err != nil {
		return err
	}

	fmt.Printf("\n📦 %s\n", model.Name)
	fmt.Printf("═══════════════════════════════════════════════════════════════════════\n\n")
	fmt.Printf("ID:              %s\n", modelID)
	fmt.Printf("Runtime:         %s\n", model.Runtime)
	fmt.Printf("Size:            %s parameters\n", model.Size)
	fmt.Printf("Quantization:    %s\n", model.Quantization)
	fmt.Printf("Context Size:    %s tokens\n", formatNumber(model.ContextSize))
	fmt.Printf("VRAM Estimate:   %s\n", model.VRAMEstimate)
	fmt.Printf("\n")

	fmt.Printf("Description:\n")
	fmt.Printf("  %s\n\n", model.Description)

	if len(model.UseCases) > 0 {
		fmt.Printf("Use Cases:\n")
		for _, uc := range model.UseCases {
			fmt.Printf("  • %s\n", formatUseCase(uc))
		}
		fmt.Printf("\n")
	}

	fmt.Printf("Resource Requirements:\n")
	fmt.Printf("  CPU:         %s\n", model.Resources.CPU)
	fmt.Printf("  Memory:      %s\n", model.Resources.Memory)
	fmt.Printf("  GPU Memory:  %s\n", model.Resources.GPUMemory)
	if model.Runtime == "llamacpp" {
		fmt.Printf("  GPU Layers:  %d\n", model.GPULayers)
	}
	fmt.Printf("\n")

	printCatalogRuntimeSettings(model)

	if len(model.Tags) > 0 {
		fmt.Printf("Tags: %s\n\n", strings.Join(model.Tags, ", "))
	}

	if model.Notes != "" {
		fmt.Printf("⚠️  Notes: %s\n\n", model.Notes)
	}

	fmt.Printf("═══════════════════════════════════════════════════════════════════════\n")
	fmt.Printf("🚀 Quick Deploy:\n\n")
	if model.Runtime == "llamacpp" {
		fmt.Printf("  # CPU deployment\n")
		fmt.Printf("  llmkube deploy %s\n\n", modelID)
	}
	fmt.Printf("  # GPU deployment (recommended)\n")
	fmt.Printf("  llmkube deploy %s --gpu\n\n", modelID)
	fmt.Printf("  # Custom configuration\n")
	fmt.Printf("  llmkube deploy %s --gpu --replicas 3 --context 16384\n\n", modelID)

	fmt.Printf("🔗 Homepage: %s\n", model.Homepage)
	fmt.Printf("🔗 Source:   %s\n\n", model.Source)

	return nil
}

// printCatalogRuntimeSettings shows what deploy will apply beyond the common
// fields, and where the entry was run. It prints only what the entry sets, so
// GGUF entries without these fields get no empty section.
func printCatalogRuntimeSettings(model *Model) {
	var settings [][2]string
	add := func(label, value string) {
		if value != "" {
			settings = append(settings, [2]string{label + ":", value})
		}
	}
	add("Files", strings.Join(model.Files, ", "))
	if gpu := model.GPU; gpu != nil {
		add("GPU Count", fmt.Sprint(gpu.Count))
		if gpu.TensorParallelSize != nil {
			add("Tensor Parallel", fmt.Sprint(*gpu.TensorParallelSize))
		}
	}
	add("Served Name", model.ServedModelName)
	if model.Parsers != nil {
		add("Tool Parser", model.Parsers.ToolCall)
		add("Reasoning Parser", model.Parsers.Reasoning)
	}
	add("Extra Args", strings.Join(model.ExtraArgs, " "))

	if len(settings) > 0 {
		fmt.Printf("Runtime Settings:\n")
		for _, setting := range settings {
			fmt.Printf("  %-17s %s\n", setting[0], setting[1])
		}
		fmt.Printf("\n")
	}
	if model.Validated != nil {
		fmt.Printf("Validated: %s, LLMKube %s\n\n", model.Validated.Hardware, model.Validated.LLMKube)
	}
}

func containsTag(tags []string, tag string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, tag) {
			return true
		}
	}
	return false
}

func formatUseCase(uc string) string {
	words := strings.Split(uc, "-")
	for i, word := range words {
		if len(word) > 0 {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func formatNumber(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1000000 {
		return fmt.Sprintf("%d,%03d", n/1000, n%1000)
	}
	return fmt.Sprintf("%d,%03d,%03d", n/1000000, (n/1000)%1000, n%1000)
}
