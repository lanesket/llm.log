package cli

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lanesket/llm.log/internal/pricing"
	"github.com/lanesket/llm.log/internal/proxy"
	"github.com/lanesket/llm.log/internal/storage"
	"github.com/lanesket/llm.log/internal/ui"
	"github.com/lanesket/llm.log/web"
	"github.com/spf13/cobra"
)

var reverseCmd = &cobra.Command{
	Use:   "reverse",
	Short: "Run as a reverse proxy to an upstream LLM API (for servers, not laptops)",
	Long: `Forwards requests to --upstream and records usage in local SQLite.

Clients send requests to this server instead of the upstream, e.g.
  http://localhost:8080/v1/chat/completions
The Authorization header is passed through unchanged.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		listen, _ := cmd.Flags().GetString("listen")
		upstream, _ := cmd.Flags().GetString("upstream")
		if upstream == "" {
			return errors.New("--upstream is required")
		}

		dir := DataDir()
		store, err := storage.Open(dir)
		if err != nil {
			return err
		}
		defer store.Close()

		priceDB := pricing.NewDB(dir)
		go priceDB.UpdateIfStale()
		priceDB.StartAutoUpdate()

		h, p, err := proxy.NewReverseHandler(upstream, store, priceDB)
		if err != nil {
			return err
		}
		webFS, err := fs.Sub(web.DistFS, "dist")
		if err != nil {
			return err
		}
		uiHandler := ui.New(store, dir, webFS, false)
		uiHandler.SetReverseUpstream(upstream)
		srv := &http.Server{Addr: listen, Handler: routeRequest(h, uiHandler), ReadHeaderTimeout: 30 * time.Second}

		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sig
			log.Println("shutting down...")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			_ = p.Shutdown()
		}()

		log.Printf("reverse proxy listening on %s -> %s", listen, upstream)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	},
}

func init() {
	reverseCmd.Flags().String("listen", ":8080", "address to listen on")
	reverseCmd.Flags().String("upstream", "", "upstream base URL, e.g. https://llm-gateway-admin.adobe.io")
	rootCmd.AddCommand(reverseCmd)
}

// routeRequest serves browser GETs (the llm.log UI and its API) itself; API calls, /v1/ and
// everything else go to the proxy.
func routeRequest(api, ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isAPI := strings.HasPrefix(r.URL.Path, "/v1/") || r.URL.Path == "/healthz" || proxy.IsLLMPath(r.URL.Path)
		if r.Method == http.MethodGet && !isAPI {
			ui.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}
