package recipe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/promptfence"
)

const (
	// CurrentVersion is the newest supported recipe format version.
	CurrentVersion = 2
	// MaxBytes is the largest recipe document Parse accepts.
	MaxBytes = 64 * 1024
	// MaxStepsLimit is the largest turn step ceiling a recipe may declare.
	MaxStepsLimit = 200
)

// Recipe is a reusable prompt bundle.
type Recipe struct {
	Version     int         `json:"version"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Goal        string      `json:"goal"`
	Context     string      `json:"context"`
	Inputs      []Input     `json:"inputs"`
	ModelHint   *ModelHint  `json:"model_hint"`
	ReadOnly    bool        `json:"read_only,omitempty"`
	MaxSteps    int         `json:"max_steps,omitempty"`
	Criteria    []Criterion `json:"criteria,omitempty"`
}

// Criterion declares one acceptance criterion evaluated during code review.
// Its id/text JSON shape matches agentflow.Criterion.
type Criterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Input declares a value used by a recipe. A nil Default requires a caller
// supplied value; a non-nil Default is the exact fallback, including empty.
type Input struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Default     *string `json:"default"`
}

// ModelHint suggests a configured model selection key.
type ModelHint struct {
	Role    string `json:"role"`
	UseCase string `json:"use_case"`
}

// Parse validates and decodes a recipe document up to MaxBytes. It returns a
// zero Recipe on error.
func Parse(data []byte) (Recipe, error) {
	recipe, err := parse(data)
	if err != nil {
		return Recipe{}, fmt.Errorf("recipe: %w", err)
	}
	return recipe, nil
}

func parse(data []byte) (Recipe, error) {
	if len(data) > MaxBytes {
		return Recipe{}, fmt.Errorf("size: exceeds %d bytes", MaxBytes)
	}
	if !utf8.Valid(data) {
		return Recipe{}, fmt.Errorf("UTF-8: invalid encoding")
	}
	if isEmptyDocument(data) {
		return Recipe{}, fmt.Errorf("empty document")
	}
	hasCriteria, err := checkJSONKeys(data)
	if err != nil {
		return Recipe{}, err
	}

	var recipe Recipe
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&recipe); err != nil {
		return Recipe{}, fmt.Errorf("decode: %w", err)
	}
	var trailing any
	err = dec.Decode(&trailing)
	if err == nil {
		return Recipe{}, fmt.Errorf("decode: extra value")
	}
	if !errors.Is(err, io.EOF) {
		return Recipe{}, fmt.Errorf("decode trailing data: %w", err)
	}
	if err := validateWithKeyPresence(recipe, hasCriteria); err != nil {
		return Recipe{}, err
	}
	return recipe, nil
}

// Load reads and parses the regular file at path. Symlinks are followed to
// their targets. It returns a zero Recipe on error.
func Load(path string) (Recipe, error) {
	before, err := os.Stat(path)
	if err != nil {
		return Recipe{}, fmt.Errorf("recipe: load %q: stat: %w", path, err)
	}
	if !before.Mode().IsRegular() {
		return Recipe{}, fmt.Errorf("recipe: load %q: target is not a regular file", path)
	}

	f, err := openRecipeFile(path)
	if err != nil {
		return Recipe{}, fmt.Errorf("recipe: load %q: open: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	recipe, err := loadOpened(f, before)
	if err != nil {
		return Recipe{}, fmt.Errorf("recipe: load %q: %w", path, err)
	}
	return recipe, nil
}

func loadOpened(f *os.File, before fs.FileInfo) (Recipe, error) {
	after, err := f.Stat()
	if err != nil {
		return Recipe{}, fmt.Errorf("stat opened file: %w", err)
	}
	if !after.Mode().IsRegular() {
		return Recipe{}, fmt.Errorf("opened target is not a regular file")
	}
	if !os.SameFile(before, after) {
		return Recipe{}, fmt.Errorf("file identity changed while opening")
	}

	data, err := readCapped(f)
	if err != nil {
		return Recipe{}, err
	}
	return parse(data)
}

func readCapped(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("size: exceeds %d bytes", MaxBytes)
	}
	return data, nil
}

func isEmptyDocument(data []byte) bool {
	for _, b := range data {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
	}
	return true
}

type jsonScope uint8

const (
	scopeRoot jsonScope = iota
	scopeInputsArray
	scopeInput
	scopeModelHint
	scopeCriteriaArray
	scopeCriterion
)

func checkJSONKeys(data []byte) (bool, error) {
	type containerState struct {
		scope     jsonScope
		keys      map[string]struct{}
		key       string
		expectKey bool
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return false, fmt.Errorf("decode: %w", err)
	}
	if tok != json.Delim('{') {
		return false, fmt.Errorf("root: must be an object")
	}

	hasCriteria := false
	stack := []*containerState{{scope: scopeRoot, keys: map[string]struct{}{}, expectKey: true}}
	for len(stack) > 0 {
		tok, err = dec.Token()
		if err != nil {
			return false, fmt.Errorf("decode: %w", err)
		}
		top := stack[len(stack)-1]
		if delimiter, ok := tok.(json.Delim); ok {
			if delimiter == '}' || delimiter == ']' {
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					parent := stack[len(stack)-1]
					if parent.scope != scopeInputsArray && parent.scope != scopeCriteriaArray {
						parent.expectKey = true
					}
				}
				continue
			}

			switch top.scope {
			case scopeInputsArray:
				if delimiter != '{' {
					return false, fmt.Errorf("inputs: entries must be objects")
				}
				stack = append(stack, &containerState{scope: scopeInput, keys: map[string]struct{}{}, expectKey: true})
			case scopeCriteriaArray:
				if delimiter != '{' {
					return false, fmt.Errorf("criteria: entries must be objects")
				}
				stack = append(stack, &containerState{scope: scopeCriterion, keys: map[string]struct{}{}, expectKey: true})
			default:
				if top.scope == scopeRoot {
					switch top.key {
					case "inputs":
						if delimiter != '[' {
							return false, fmt.Errorf("inputs: must be an array")
						}
						stack = append(stack, &containerState{scope: scopeInputsArray})
						continue
					case "model_hint":
						if delimiter != '{' {
							return false, fmt.Errorf("model_hint: must be an object")
						}
						stack = append(stack, &containerState{scope: scopeModelHint, keys: map[string]struct{}{}, expectKey: true})
						continue
					case "criteria":
						if delimiter != '[' {
							return false, fmt.Errorf("criteria: must be an array")
						}
						stack = append(stack, &containerState{scope: scopeCriteriaArray})
						continue
					}
				}
				// Scalar fields must fail before nested contents reach diagnostics.
				return false, fmt.Errorf("%s: must be a scalar value", top.key)
			}
			continue
		}

		if top.scope == scopeInputsArray {
			continue
		}
		if top.scope == scopeCriteriaArray {
			return false, fmt.Errorf("criteria: entries must be objects")
		}
		if !top.expectKey {
			if top.scope == scopeRoot && top.key == "criteria" && tok != nil {
				return false, fmt.Errorf("criteria: must be an array")
			}
			top.expectKey = true
			continue
		}
		key, ok := tok.(string)
		if !ok {
			return false, fmt.Errorf("decode: object key is not a string")
		}
		if !knownJSONKey(top.scope, key) {
			return false, fmt.Errorf("decode: json: unknown field %q", key)
		}
		if _, duplicate := top.keys[key]; duplicate {
			return false, fmt.Errorf("duplicate key %q", key)
		}
		top.keys[key] = struct{}{}
		top.key = key
		top.expectKey = false
		if top.scope == scopeRoot && key == "criteria" {
			hasCriteria = true
		}
	}
	return hasCriteria, nil
}

func knownJSONKey(scope jsonScope, key string) bool {
	switch scope {
	case scopeRoot:
		switch key {
		case "version", "name", "description", "goal", "context", "inputs", "model_hint",
			"read_only", "max_steps", "criteria":
			return true
		}
	case scopeInput:
		switch key {
		case "name", "description", "default":
			return true
		}
	case scopeModelHint:
		switch key {
		case "role", "use_case":
			return true
		}
	case scopeCriterion:
		switch key {
		case "id", "text":
			return true
		}
	}
	return false
}

func validate(recipe Recipe) error {
	return validateWithKeyPresence(recipe, len(recipe.Criteria) > 0)
}

func validateWithKeyPresence(recipe Recipe, hasCriteriaKey bool) error {
	if recipe.Version != 1 && recipe.Version != CurrentVersion {
		return fmt.Errorf("version: must be 1 or %d", CurrentVersion)
	}
	if recipe.Version == 1 && (hasCriteriaKey || len(recipe.Criteria) > 0) {
		return fmt.Errorf("criteria: requires version %d", CurrentVersion)
	}
	if !validName(recipe.Name, true) {
		return fmt.Errorf("name: must match [a-z][a-z0-9_-]*")
	}
	if strings.TrimSpace(recipe.Description) == "" {
		return fmt.Errorf("description: must be nonblank")
	}
	if strings.TrimSpace(recipe.Goal) == "" {
		return fmt.Errorf("goal: must be nonblank")
	}
	inputNames := make(map[string]struct{}, len(recipe.Inputs))
	for i, input := range recipe.Inputs {
		if !validName(input.Name, false) {
			return fmt.Errorf("inputs[%d].name: must match [a-z][a-z0-9_]*", i)
		}
		if _, exists := inputNames[input.Name]; exists {
			return fmt.Errorf("inputs[%d].name: duplicate %q", i, input.Name)
		}
		inputNames[input.Name] = struct{}{}
	}
	if recipe.MaxSteps < 0 || recipe.MaxSteps > MaxStepsLimit {
		return fmt.Errorf("max_steps: must be between 0 and %d", MaxStepsLimit)
	}
	if err := validateModelHint(recipe.ModelHint); err != nil {
		return err
	}
	return validateCriteria(recipe.Criteria)
}

func validateCriteria(criteria []Criterion) error {
	seenIDs := make(map[string]struct{}, len(criteria))
	for i, c := range criteria {
		trimmedID := strings.TrimSpace(c.ID)
		if !promptfence.ValidCriterionID(c.ID) {
			return fmt.Errorf("criteria[%d].id: must be nonblank and contain no control, format or line separator characters", i)
		}
		if _, exists := seenIDs[trimmedID]; exists {
			return fmt.Errorf("criteria[%d].id: duplicate %q", i, trimmedID)
		}
		seenIDs[trimmedID] = struct{}{}
		if strings.TrimSpace(c.Text) == "" {
			return fmt.Errorf("criteria[%d].text: must be nonblank", i)
		}
	}
	return nil
}

func validName(value string, allowHyphen bool) bool {
	if value == "" || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || allowHyphen && c == '-' {
			continue
		}
		return false
	}
	return true
}

func validateModelHint(hint *ModelHint) error {
	if hint == nil {
		return nil
	}
	if (hint.Role == "") == (hint.UseCase == "") {
		return fmt.Errorf("model_hint: exactly one of role or use_case is required")
	}
	if hint.Role != "" {
		if strings.TrimSpace(hint.Role) == "" || containsHintControl(hint.Role) {
			return fmt.Errorf("model_hint.role: must be nonblank and contain no control or format characters")
		}
		return nil
	}
	if strings.TrimSpace(hint.UseCase) == "" || containsHintControl(hint.UseCase) {
		return fmt.Errorf("model_hint.use_case: must be nonblank and contain no control or format characters")
	}
	return nil
}

func containsHintControl(value string) bool {
	return strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0
}
