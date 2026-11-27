//go:build !cgo

package main

// The real entry points live in main.go and need cgo. This stub keeps the
// package buildable (vet, tests) on machines without a C toolchain.
func main() {}
