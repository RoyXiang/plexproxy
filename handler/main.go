package handler

import (
	"log"
	"net/http"
	"os"
)

var (
	plexClient *PlexClient

	emptyStruct = struct{}{}
)

func init() {
	plexClient = NewPlexClient(PlexConfig{
		BaseUrl:          os.Getenv("PLEX_BASEURL"),
		Token:            os.Getenv("PLEX_TOKEN"),
		PlaxtUrl:         os.Getenv("PLAXT_URL"),
		StaticCacheSize:  os.Getenv("STATIC_CACHE_SIZE"),
		StaticCacheTtl:   os.Getenv("STATIC_CACHE_TTL"),
		RedirectWebApp:   os.Getenv("REDIRECT_WEB_APP"),
		DisableTranscode: os.Getenv("DISABLE_TRANSCODE"),
		NoRequestLogs:    os.Getenv("NO_REQUEST_LOGS"),
	})
}

func NewRouter() http.Handler {
	if plexClient == nil {
		log.Fatalln("Please configure PLEX_BASEURL as a valid URL at first")
	}
	mux := http.NewServeMux()

	// Long-lived notification streams bypass traffic locking and response caching.
	mux.Handle("GET /:/websockets/", plexClient)
	mux.Handle("GET /:/eventsource/", plexClient)

	staticHandler := trafficMiddleware(staticMiddleware(plexClient))
	mux.Handle("GET /library/media/{key}/chapterImages/{id}", staticHandler)
	mux.Handle("GET /library/metadata/{key}/art/{id}", staticHandler)
	mux.Handle("GET /library/metadata/{key}/thumb/{id}", staticHandler)
	mux.Handle("GET /photo/:/transcode", staticHandler)
	mux.Handle("GET /web/js/", staticHandler)
	mux.Handle("GET /web/static/", staticHandler)

	mux.Handle("GET /", trafficMiddleware(dynamicMiddleware(plexClient)))
	mux.Handle("/", trafficMiddleware(plexClient))

	var h http.Handler = mux
	h = recovererMiddleware(h)
	h = wrapMiddleware(h)
	if !plexClient.NoRequestLogs {
		h = loggerMiddleware(h)
	}
	h = normalizeMiddleware(h)
	return h
}
