package frozencfg

// ExportedConfig has exported //gosree:ro fields: importing packages may read them, not write them.
type ExportedConfig struct {
	Host   string            /*gosree:ro*/ // want Host:"frozen"
	Port   int               /*gosree:ro*/ // want Port:"frozen"
	Routes map[string]string /*gosree:ro*/ // want Routes:"frozen"
	Tags   []string          /*gosree:ro*/ // want Tags:"frozen"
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
