// Generate distributable license notices from the pinned vendor tree.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	out := flag.String("o", "THIRD_PARTY_NOTICES.txt", "output file")
	check := flag.Bool("check", false, "verify output file matches vendored modules")
	flag.Parse()
	manifest, err := os.ReadFile("vendor/modules.txt")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	type modEntry struct{ module, version string }
	var modules []modEntry
	moduleSet := map[string]bool{}
	for _, line := range strings.Split(string(manifest), "\n") {
		if !strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		modules = append(modules, modEntry{module: fields[1], version: fields[2]})
		moduleSet[fields[1]] = true
	}
	var result bytes.Buffer
	result.WriteString("ExcelLens third-party notices\n\nPinned pure-Go dependencies are compiled into the application.\nNo external archive program is required at runtime.\nExact source versions are recorded below and in vendor/modules.txt.\n\n")
	for _, entry := range modules {
		module, version := entry.module, entry.version
		root := filepath.Join("vendor", filepath.FromSlash(module))
		var licenses []string
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != root {
					if relFromVendor, relErr := filepath.Rel("vendor", path); relErr == nil && moduleSet[filepath.ToSlash(relFromVendor)] {
						return filepath.SkipDir
					}
				}
				return nil
			}
			name := strings.ToUpper(d.Name())
			if strings.HasSuffix(name, ".GO") {
				return nil
			}
			for _, prefix := range []string{"LICENSE", "COPYING", "COPYRIGHT", "NOTICE"} {
				if strings.HasPrefix(name, prefix) {
					licenses = append(licenses, path)
					break
				}
			}
			return nil
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if len(licenses) == 0 {
			fmt.Fprintln(os.Stderr, "no license found for "+module)
			os.Exit(1)
		}
		sort.Slice(licenses, func(i, j int) bool {
			ri, _ := filepath.Rel(root, licenses[i])
			rj, _ := filepath.Rel(root, licenses[j])
			return filepath.ToSlash(ri) < filepath.ToSlash(rj)
		})
		fmt.Fprintf(&result, "============================================================\n%s %s\n============================================================\n", module, version)
		for _, path := range licenses {
			raw, err := os.ReadFile(path)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			rel, _ := filepath.Rel(root, path)
			fmt.Fprintf(&result, "\n--- %s ---\n%s\n", filepath.ToSlash(rel), raw)
		}
		result.WriteString("\n")
	}
	want := bytes.ReplaceAll(result.Bytes(), []byte("\r\n"), []byte("\n"))
	if *check {
		got, err := os.ReadFile(*out)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
			fmt.Fprintf(os.Stderr, "stale %s; run go run ./tools/notices\n", *out)
			os.Exit(1)
		}
		return
	}
	if err := os.WriteFile(*out, want, 0644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d bytes)\n", *out, len(want))
}
