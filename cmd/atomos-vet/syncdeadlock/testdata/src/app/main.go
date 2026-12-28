package main // want "potential cross-package sync deadlock"
import (
	_ "bank"
	_ "wallet"
)

func main() {}
