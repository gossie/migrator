package migrator

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"reflect"
	"runtime"
	"strings"
)

// checksum hashes the source code of the function that m executes. The source
// is looked up in sources.
func checksum(m Migration, sources fs.FS) (string, error) {
	if sources == nil {
		return "", errors.New("no sources given")
	}
	pc, err := entryPoint(m)
	if err != nil {
		return "", err
	}
	f := runtime.FuncForPC(pc)
	file, line := f.FileLine(pc)

	path, err := findFile(sources, file)
	if err != nil {
		return "", err
	}
	src, err := fs.ReadFile(sources, path)
	if err != nil {
		return "", err
	}
	code, err := findFunction(src, f.Name(), line)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return hashTokens(code), nil
}

func entryPoint(m Migration) (uintptr, error) {
	if mf, ok := m.(MigrationFunc); ok {
		return reflect.ValueOf(mf).Pointer(), nil
	}
	t := reflect.TypeOf(m)
	// For a pointer to a type with a value receiver, the method of the pointer
	// type is a compiler-generated wrapper without source code.
	if t.Kind() == reflect.Pointer && t.Elem().Implements(reflect.TypeFor[Migration]()) {
		t = t.Elem()
	}
	method, ok := t.MethodByName("Migrate")
	if !ok || t.Kind() == reflect.Interface {
		return 0, fmt.Errorf("cannot determine the Migrate method of %s", t)
	}
	return method.Func.Pointer(), nil
}

// findFile returns the path in sources that denotes the given source file. The
// paths in sources are relative to the embedding package, so they are suffixes
// of file. The longest one is the most specific.
func findFile(sources fs.FS, file string) (string, error) {
	var found string
	err := fs.WalkDir(sources, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix("/"+file, "/"+path) && len(path) > len(found) {
			found = path
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("source file %s is not part of the given sources", file)
	}
	return found, nil
}

// findFunction returns the source code of the function with the given runtime
// name whose code starts at line.
func findFunction(src []byte, name string, line int) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	name = strings.ReplaceAll(name, "[...]", "") // type parameters
	name = name[strings.LastIndex(name, ".")+1:]

	var declared, innermost ast.Node
	var starting []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil || line < fset.Position(n.Pos()).Line || line > fset.Position(n.End()).Line {
			// Comments are not parsed, so nothing outside of n belongs to it.
			return false
		}
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Name.Name == name {
				declared = n
			}
		case *ast.FuncLit:
			innermost = n
			if fset.Position(n.Pos()).Line == line {
				starting = append(starting, n)
			}
		}
		return true
	})

	var node ast.Node
	switch {
	case declared != nil:
		node = declared
	case len(starting) > 1:
		return nil, fmt.Errorf("several function literals start in line %d, put them on separate lines", line)
	case len(starting) == 1:
		node = starting[0]
	case innermost != nil:
		// Without a function prologue the code starts at a line of the body.
		node = innermost
	default:
		return nil, fmt.Errorf("function %s not found at line %d", name, line)
	}
	tf := fset.File(node.Pos())
	return src[tf.Offset(node.Pos()):tf.Offset(node.End())], nil
}

// hashTokens hashes the Go tokens in code, which makes the result independent
// of comments and formatting.
func hashTokens(code []byte) string {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", -1, len(code)), code, nil, 0)

	h := sha256.New()
	var separator string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return hex.EncodeToString(h.Sum(nil))
		}
		// Whether a separator precedes a closing bracket only depends on
		// whether there is a line break in between.
		if tok != token.RPAREN && tok != token.RBRACE && tok != token.RBRACK {
			h.Write([]byte(separator))
		}
		separator = ""
		if tok == token.SEMICOLON || tok == token.COMMA {
			separator = tok.String() + "\n"
			continue
		}
		fmt.Fprintf(h, "%s %q\n", tok, lit)
	}
}
