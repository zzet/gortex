// Stand-in for gh auth token. Only the requested hostname is recorded.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 5 || os.Args[1] != "auth" || os.Args[2] != "token" || os.Args[3] != "--hostname" {
		os.Exit(2)
	}
	host := os.Args[4]
	f, err := os.OpenFile(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(3)
	}
	fmt.Fprintln(f, host)
	f.Close()
	if _, err := os.Stat(".git"); !os.IsNotExist(err) || os.Getenv("GH_PROMPT_DISABLED") != "1" || os.Getenv("GIT_DIR") != "" {
		os.Exit(4)
	}
	const token = "synthetic-cli-credential"
	fmt.Fprintln(os.Stderr, token)
	switch host {
	case "fail.example":
		fmt.Println(token)
		os.Exit(1)
	case "blank.example":
		fmt.Println(" ")
	case "malformed.example":
		fmt.Println(token + "\r\nnot-a-token")
	case "oversize.example":
		fmt.Println(strings.Repeat("a", 8192))
	case "blocked.example":
		time.Sleep(time.Minute)
	case "rotated.example":
		fmt.Println("rotated-credential")
	default:
		fmt.Print(token + "\r\n")
	}
}
