package frozencfg

// ExportedConfig is a //gosree:imm struct with exported //gosree:ro fields and a //gosree:ro map/slice.
//
//gosree:imm
type ExportedConfig struct { // want ExportedConfig:"imm"
	Host   string            //gosree:ro
	Port   int               //gosree:ro
	Routes map[string]string //gosree:ro
	Tags   []string          //gosree:ro
}

// PlainConfig is NOT //gosree:imm, but returned from a //gosree:frozen constructor.
type PlainConfig struct {
	Host   string
	Routes map[string]string
}

//gosree:frozen
func NewExportedConfig(host string) *ExportedConfig { // want NewExportedConfig:"ownership summary" NewExportedConfig:"frozen"
	c := &ExportedConfig{Host: host, Port: 8080}
	c.Routes = map[string]string{"/": "home"}
	c.Routes["/health"] = "ok"
	c.Tags = []string{"prod"}
	return c
}

//gosree:frozen
func NewPlainConfig(host string) *PlainConfig { // want NewPlainConfig:"ownership summary" NewPlainConfig:"frozen"
	c := &PlainConfig{Host: host}
	c.Routes = map[string]string{"/": "home"}
	return c
}

//gosree:frozen
var GlobalLookup = map[string]int{"a": 1, "b": 2} // want GlobalLookup:"frozen"

func init() {
	GlobalLookup["c"] = 3
}
