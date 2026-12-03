// Command winurlhandler is the installer custom action that preserves a
// foreign URL scheme handler across an uninstall of binggantv.
package main

import (
	"os"

	"binggantv/scripts/winurlhandler"
)

func main() {
	os.Exit(winurlhandler.Main(os.Args[1:]))
}
