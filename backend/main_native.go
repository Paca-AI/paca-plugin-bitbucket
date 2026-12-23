//go:build !wasip1

package main

// main exists so that `go build` works outside the WASM target; the plugin only
// runs as a wasip1 module inside Paca.
func main() {}
