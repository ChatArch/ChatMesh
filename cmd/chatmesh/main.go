// Command chatmesh is a peer-to-peer file tool for a handful of intranet machines.
package main

import (
	"os"

	"github.com/ChatArch/ChatMesh/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
