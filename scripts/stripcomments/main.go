package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strings"
)

var keep = regexp.MustCompile(`^//(go:|line |nolint|lint:|\s*#nosec|\s*Code generated)`)

func main() {
	for _, path := range os.Args[1:] {
		if err := strip(path); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(1)
		}
	}
}

type span struct{ from, to int }

func strip(path string) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return err
	}
	file := fset.File(f.Pos())
	var spans []span
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if keep.MatchString(c.Text) {
				continue
			}
			spans = append(spans, span{file.Offset(c.Pos()), file.Offset(c.End())})
		}
	}
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from > spans[j].from })
	out := string(src)
	for _, s := range spans {
		before := out[:s.from]
		after := out[s.to:]
		lineStart := strings.LastIndexByte(before, '\n') + 1
		onlyComment := strings.TrimSpace(before[lineStart:]) == ""
		restOfLine := after
		if i := strings.IndexByte(after, '\n'); i >= 0 {
			restOfLine = after[:i]
		}
		if onlyComment && strings.TrimSpace(restOfLine) == "" {
			if i := strings.IndexByte(after, '\n'); i >= 0 {
				after = after[i+1:]
			} else {
				after = ""
			}
			before = before[:lineStart]
		} else {
			before = strings.TrimRight(before, " \t")
		}
		out = before + after
	}
	return os.WriteFile(path, []byte(out), 0o644)
}
