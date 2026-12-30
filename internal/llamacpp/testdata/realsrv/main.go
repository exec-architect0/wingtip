// Command realsrv starts a REAL llama.cpp llama-server for the
// real-model e2e harness and prints its URL. It is the same downloader
// and launcher `wingtip llama init` uses in production.
//
// Without WINGTIP_REAL_GGUF it serves the 45 KB random-weight grammar
// model (real server, real streaming, real GBNF enforcement — content
// is garbage but every reply it can produce is a valid wingtip turn).
// With WINGTIP_REAL_GGUF (and optionally WINGTIP_REAL_MMPROJ) it
// serves a real model — a real vision model makes the pass a true
// end-to-end vision loop.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/exec-architect0/wingtip/internal/llamacpp"
)

func main() {
	if llamacpp.ServerBin() == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, build, err := llamacpp.DownloadServer(ctx, "", false)
		if err != nil {
			fmt.Fprintln(os.Stderr, "realsrv: llama-server download:", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "realsrv: downloaded llama-server build %s\n", build)
	}
	files := llamacpp.ModelFiles{
		Model:  os.Getenv("WINGTIP_REAL_GGUF"),
		MMProj: os.Getenv("WINGTIP_REAL_MMPROJ"),
	}
	if files.Model == "" {
		files.Model = filepath.Join(llamacpp.ModelsDir(), "tiny-random.gguf")
		if _, err := os.Stat(files.Model); err != nil {
			if err := llamacpp.WriteTinyGGUF(files.Model); err != nil {
				fmt.Fprintln(os.Stderr, "realsrv: tiny gguf:", err)
				os.Exit(1)
			}
		}
	}
	srv, err := llamacpp.Start(llamacpp.Spec{Context: 4096}, files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "realsrv:", err)
		os.Exit(1)
	}
	fmt.Printf("REALSRV_URL=%s\n", srv.BaseURL())
	if exited, err := srv.Exited(); exited {
		fmt.Fprintln(os.Stderr, "realsrv: server exited:", err)
		os.Exit(1)
	}
	select {} // serve until the harness kills it
}
