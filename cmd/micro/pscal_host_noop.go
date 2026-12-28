//go:build !pscal_embed

package main

import "fmt"

// What a start prints goes to the process's own standard output here.
func pscalBeginStartOutput() {}
func pscalEndStartOutput()   {}

func pscalPrint(text string) {
	fmt.Print(text)
}
