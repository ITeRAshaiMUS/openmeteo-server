package searoute

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"sync"
)

//go:embed data/ports.json
var portsJSON []byte

// Port is one record of searoute-ts' PORTS (UN/LOCODE seaports from marchah/sea-ports).
type Port struct {
	Name        string     `json:"name"`
	Country     string     `json:"country"`
	Coordinates [2]float64 `json:"coordinates"` // [lon, lat]
}

// PortEntry is a Port with its UN/LOCODE key.
type PortEntry struct {
	Code string
	Port
}

var (
	portsOnce sync.Once
	portsMap  map[string]Port
	portsList []PortEntry
)

func loadPorts() {
	portsOnce.Do(func() {
		dec := json.NewDecoder(bytes.NewReader(portsJSON))
		must := func(err error) {
			if err != nil {
				panic("searoute: embedded ports: " + err.Error())
			}
		}
		_, err := dec.Token() // {
		must(err)
		m := map[string]Port{}
		var list []PortEntry
		for dec.More() {
			tok, err := dec.Token()
			must(err)
			code := tok.(string)
			var p Port
			must(dec.Decode(&p))
			if _, dup := m[code]; !dup {
				list = append(list, PortEntry{Code: code, Port: p})
			} else { // JSON.parse keeps the first position and the last value
				for i := range list {
					if list[i].Code == code {
						list[i].Port = p
					}
				}
			}
			m[code] = p
		}
		portsMap, portsList = m, list
	})
}

// Ports returns PORTS keyed by UN/LOCODE. The map is shared: do not modify it.
func Ports() map[string]Port {
	loadPorts()
	return portsMap
}

// PortList returns PORTS in the order Object.entries(PORTS) yields them (the data file's order),
// which matters for stable sorts over equal keys. The slice is shared: do not modify it.
func PortList() []PortEntry {
	loadPorts()
	return portsList
}
