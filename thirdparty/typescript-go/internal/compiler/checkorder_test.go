package compiler

import (
	"fmt"
	"testing"

	"github.com/microsoft/typescript-go/internal/bundled"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/tsoptions"
	"github.com/microsoft/typescript-go/internal/vfs/vfstest"
	"gotest.tools/v3/assert"
)

// Each checker gets its files in program order, in a single group, so the
// files of a checker are always checked in the same order (TS2589 positions
// depend on it).
func TestFilesByCheckerKeepsProgramOrder(t *testing.T) {
	t.Parallel()
	if !bundled.Embedded {
		t.Skip("bundled files are not embedded")
	}

	for _, checkers := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("checkers=%d", checkers), func(t *testing.T) {
			t.Parallel()
			fs := bundled.WrapFS(vfstest.FromMap[any](nil, false /*useCaseSensitiveFileNames*/))
			var names []string
			for i := range 7 {
				name := fmt.Sprintf("/src/f%d.ts", i)
				_ = fs.WriteFile(name, fmt.Sprintf("export const v%d = %d;\n", i, i), false)
				names = append(names, name)
			}
			opts := core.CompilerOptions{Checkers: &checkers, NoLib: core.TSTrue}
			program := NewProgram(ProgramOptions{
				Config: &tsoptions.ParsedCommandLine{
					ParsedConfig: &core.ParsedOptions{FileNames: names, CompilerOptions: &opts},
				},
				Host: NewCompilerHost("/src", fs, bundled.LibPath(), nil, nil),
			})

			files := program.GetSourceFiles()
			groups := program.filesByChecker(files)
			assert.Equal(t, len(groups), min(checkers, len(files)))

			seen := 0
			pool := program.checkerPool.(*checkerPool)
			for _, group := range groups {
				for j, i := range group {
					if j > 0 {
						assert.Assert(t, group[j-1] < i, "files of a checker in program order")
					}
					assert.Equal(t, pool.fileAssociations[files[i]], pool.fileAssociations[files[group[0]]], "one checker per group")
					seen++
				}
			}
			assert.Equal(t, seen, len(files))
		})
	}
}
