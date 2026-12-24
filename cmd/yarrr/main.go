package main

import (
	"fmt"
	"os"

	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/store"
)

const Version = "0.1.0-dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("yarrr", Version)
		return
	}
	cfg := config.Default()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}
	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "store error: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()
	fmt.Printf("yarrr %s initialized (sqlite_wal=%v)\n", Version, st.IsWAL())
}
