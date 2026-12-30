package configproj

import (
	"cmp"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/recipe"
)

func scanRecipes(commandsDir string) RecipeCatalog {
	out := RecipeCatalog{
		State:    RecipeStateNoLocation,
		Recipes:  []RecipeView{},
		Problems: []RecipeProblemView{},
	}
	if commandsDir == "" {
		return out
	}

	root, err := os.OpenRoot(commandsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.State = RecipeStateNotPresent
			return out
		}
		out.State = RecipeStateDirUnreadable
		out.Problems = append(out.Problems, RecipeProblemView{Code: "dir_unreadable"})
		return out
	}
	defer func() { _ = root.Close() }()

	dirFile, err := root.Open(".")
	if err != nil {
		out.State = RecipeStateDirUnreadable
		out.Problems = append(out.Problems, RecipeProblemView{Code: "dir_unreadable"})
		return out
	}
	entries, readErr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if readErr != nil {
		out.State = RecipeStateDirUnreadable
		out.Problems = append(out.Problems, RecipeProblemView{Code: "dir_unreadable"})
		return out
	}

	var filenames []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".recipe.json") {
			filenames = append(filenames, name)
		}
	}
	slices.Sort(filenames)

	if len(filenames) > maxRecipes {
		out.RecipesTruncated = true
		filenames = filenames[:maxRecipes]
	}
	if len(filenames) == 0 {
		out.State = RecipeStateEmpty
		return out
	}

	type candidate struct {
		filename  string
		rec       recipe.Recipe
		bad       bool
		code      string
		collision bool
	}
	candidates := make([]candidate, 0, len(filenames))
	claims := map[string]int{}

	for _, filename := range filenames {
		c := candidate{filename: filename}
		linfo, lerr := root.Lstat(filename)
		switch {
		case lerr != nil:
			c.bad, c.code = true, "unreadable"
		case linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular():
			c.bad, c.code = true, "not_regular"
		default:
			raw, rerr, notReg := readRegularRecipeFile(root, filename, linfo)
			switch {
			case notReg:
				c.bad, c.code = true, "not_regular"
			case rerr != nil:
				c.bad, c.code = true, "unreadable"
			default:
				parsed, perr := recipe.Parse(raw)
				if perr != nil {
					c.bad, c.code = true, "invalid"
				} else {
					c.rec = parsed
					claims[parsed.Name]++
					if golemmeta.IsReservedSlashCommand(parsed.Name) {
						c.bad = true
						c.collision = true
						c.code = "collision"
					} else if terr := recipe.ValidateTemplates(parsed); terr != nil {
						c.bad, c.code = true, "invalid"
					}
				}
			}
		}
		candidates = append(candidates, c)
	}

	for _, c := range candidates {
		if c.rec.Name != "" && claims[c.rec.Name] > 1 && !c.collision {
			c.bad = true
			c.code = "duplicate"
		}
		if c.bad {
			prob := RecipeProblemView{
				Code:     c.code,
				Filename: c.filename,
			}
			if c.code == "collision" || c.code == "duplicate" {
				prob.Name = c.rec.Name
			}
			out.Problems = append(out.Problems, prob)
			continue
		}
		out.Recipes = append(out.Recipes, projectRecipeMetadata(c.rec))
	}

	slices.SortFunc(out.Recipes, func(a, b RecipeView) int {
		return cmp.Compare(a.Name, b.Name)
	})

	if len(out.Recipes) == 0 && len(out.Problems) == 0 {
		out.State = RecipeStateEmpty
	} else {
		out.State = RecipeStateOK
	}
	return out
}

func readRegularRecipeFile(root *os.Root, filename string, linfo os.FileInfo) (raw []byte, err error, notRegular bool) {
	f, err := root.Open(filename)
	if err != nil {
		return nil, err, false
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return nil, err, false
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, nil, true
	}
	raw, err = io.ReadAll(io.LimitReader(f, recipe.MaxBytes+1))
	if err != nil {
		return nil, err, false
	}
	return raw, nil, false
}

// projectRecipeMetadata strips Goal, Context, Input.Default, and Criteria
// (template-bearing criterion Text) so only command metadata crosses the
// Stage 1 read-only Workbench boundary.
func projectRecipeMetadata(r recipe.Recipe) RecipeView {
	inputs := make([]RecipeInputView, 0, len(r.Inputs))
	usage := "/" + r.Name
	for _, in := range r.Inputs {
		required := in.Default == nil
		if required {
			usage += " <" + in.Name + ">"
		} else {
			usage += " [" + in.Name + "]"
		}
		inputs = append(inputs, RecipeInputView{
			Name:        in.Name,
			Description: in.Description,
			Required:    required,
		})
	}
	var hint *RecipeModelHintView
	if r.ModelHint != nil {
		hint = &RecipeModelHintView{
			Role:    r.ModelHint.Role,
			UseCase: r.ModelHint.UseCase,
		}
	}
	return RecipeView{
		Name:        r.Name,
		Usage:       usage,
		Description: r.Description,
		ModelHint:   hint,
		ReadOnly:    r.ReadOnly,
		MaxSteps:    r.MaxSteps,
		Inputs:      inputs,
	}
}
