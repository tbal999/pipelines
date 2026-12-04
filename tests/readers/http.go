package readers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// HTTPEvents serves addr and sends each request body down the returned channel.
// Cancelling ctx shuts the server down and then closes the channel.
func HTTPEvents(ctx context.Context, addr string) <-chan []byte {
	bodyChannel := make(chan []byte)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Unable to read body", http.StatusBadRequest)
			return
		}

		select {
		case bodyChannel <- body:
			fmt.Fprintf(w, "Request received")
		case <-ctx.Done():
			http.Error(w, "Shutting down", http.StatusServiceUnavailable)
		}
	})

	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		log.Println("Starting server on", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Println("Server failed:", err)
		}
	}()

	go func() {
		<-ctx.Done()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Shutdown waits for in-flight handlers, so none can send after the close.
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Println("Server shutdown:", err)
		}

		close(bodyChannel)
	}()

	return bodyChannel
}
