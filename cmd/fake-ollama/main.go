// Command fake-ollama imitates Ollama without models or RAM use. It lets you try
// workpool, and test the benchmark, on any machine. Its answers are nonsense.
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/JoanathanPS/swindle/internal/fake"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:11435", "address")
	models := flag.String("models", "llama3.2:3b,gemma3:4b,embeddinggemma:latest", "comma-separated model names")
	token := flag.Duration("token-delay", 20*time.Millisecond, "time per word")
	load := flag.Duration("load-delay", time.Second, "time to load a model")
	broken := flag.Float64("broken", 0, "share of chat answers to replace with text that is not valid JSON")
	flag.Parse()
	o := &fake.Ollama{TokenDelay: *token, LoadDelay: *load}
	for _, m := range strings.Split(*models, ",") {
		o.Models = append(o.Models, protocol.Model{Name: strings.TrimSpace(m), SizeBytes: 100 << 20})
	}
	if *broken > 0 {
		o.Mangle = func() bool { return rand.Float64() < *broken }
	}
	fmt.Println("fake Ollama on http://" + *listen)
	s := &http.Server{Addr: *listen, Handler: o, ReadHeaderTimeout: 5 * time.Second}
	if err := s.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
