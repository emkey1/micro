//go:build pscal_embed

package main

/*
#include <stdlib.h>
#include <string.h>
*/
import "C"

import (
	"os"
	"unsafe"
)

func pscalLookupEnv(name string) string {
	if name == "" {
		return ""
	}
	cname := C.CString(name)
	if cname == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(cname))
	value := C.getenv(cname)
	if value == nil {
		return ""
	}
	return C.GoString(value)
}

// pscalSetenv sets a variable for Go and the commands it starts. os.Setenv has set it for the whole
// process as well, whose own it isn't: that one gets back what it had.
func pscalSetenv(name, value string) {
	if os.Getenv(name) == value {
		return
	}
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	var before *C.char
	if found := C.getenv(cname); found != nil {
		before = C.strdup(found)
	}
	_ = os.Setenv(name, value)
	if before == nil {
		C.unsetenv(cname)
		return
	}
	C.setenv(cname, before, 1)
	C.free(unsafe.Pointer(before))
}
