package wayland

import (
	"fmt"
	"os"
)

var debugOn = os.Getenv("WT_DEBUG") != ""

func dbg(format string, args ...any) {
	if debugOn {
		fmt.Fprintf(os.Stderr, "WL: "+format+"\n", args...)
	}
}
