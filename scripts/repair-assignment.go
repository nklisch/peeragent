// Repair a confirmed assignment chain from before launches recorded prompt
// replacements. Supply the assignment job first, then its obsolete source,
// then the turns that inherited that source.
package main

import (
	"fmt"
	"os"

	"github.com/nklisch/peeragent/internal/app"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: go run ./scripts/repair-assignment.go SOURCE OLD [TURN ...]")
		os.Exit(2)
	}
	source, old := os.Args[1], os.Args[2]
	for _, id := range append([]string{source}, os.Args[3:]...) {
		if err := app.RepairAssignment(source, old, id); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("%s -> %s\n", id, source)
	}
}
