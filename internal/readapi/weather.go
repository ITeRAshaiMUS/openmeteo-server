package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerWeather adds the GET /read/... routes of readstore.WeatherReader.
func registerWeather(mux *http.ServeMux, r readstore.Reader) {}
