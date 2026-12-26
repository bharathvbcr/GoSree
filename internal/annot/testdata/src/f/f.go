package f

import "sync"

type Config struct {
	Host   string            //gosree:ro
	Port   int               //gosree:ro
	Routes map[string]string //gosree:ro
	a, b   string            //gosree:ro

	mu sync.Mutex
	//gosree:ro
	//gosree:guarded_by mu // want `SAFE007: //gosree:guarded_by on conflict1 conflicts with an earlier //gosree:ro`
	conflict1 int

	//gosree:guarded_by mu
	//gosree:ro // want `SAFE007: //gosree:ro on field conflict2 conflicts with an earlier //gosree:guarded_by`
	conflict2 int

	//gosree:ro
	//gosree:ro // want `SAFE007: //gosree:ro repeats the ro already on field dupField`
	dupField int

	//gosree:ro extra // want `SAFE007: //gosree:ro takes no arguments`
	badArg int

	//gosree:ro // want `SAFE007: //gosree:ro cannot annotate an embedded field`
	sync.Mutex

	//gosree:frozen // want `SAFE007: //gosree:frozen must be on a function declaration, variable declaration, or assignment statement`
	frozenField int

	// gosree:ro // want `SAFE007: .* is not a gosree directive`
	nearMissRO int
}

//gosree:frozen
var GlobalTable = map[string]int{"a": 1}

//gosree:frozen
//gosree:frozen // want `SAFE007: //gosree:frozen repeats the frozen already on dupGlobal`
var dupGlobal = map[string]int{"a": 1}

var gmu sync.Mutex

//gosree:guarded_by gmu
//gosree:frozen // want `SAFE007: //gosree:frozen on guardedGlobal conflicts with an earlier //gosree:guarded_by`
var guardedGlobal int

//gosree:frozen
//gosree:guarded_by gmu // want `SAFE007: //gosree:guarded_by on frozenThenGuarded conflicts with an earlier //gosree:frozen`
var frozenThenGuarded int

//gosree:ro // want `SAFE007: //gosree:ro must be on a struct field`
var roGlobal int

//gosree:frozen // want `SAFE007: //gosree:frozen must be on a function declaration, variable declaration, or assignment statement`
const badConst = 1

//gosree:frozen // want `SAFE007: //gosree:frozen must be on a function declaration, variable declaration, or assignment statement`
type badType struct{}

//gosree:frozen
func NewConfig() *Config {
	return &Config{Host: "localhost", Port: 8080}
}

//gosree:frozen
//gosree:frozen // want `SAFE007: //gosree:frozen repeats the frozen already on DupCtor`
func DupCtor() *Config {
	return &Config{}
}

//gosree:frozen // want `SAFE007: //gosree:frozen on function VoidFunc requires at least one return value`
func VoidFunc() {}

//gosree:frozen arg // want `SAFE007: //gosree:frozen on a function takes no arguments`
func BadArgFunc() *Config { return nil }

// gosree:frozen // want `SAFE007: .* is not a gosree directive`
func NearMissSpace() *Config { return nil }

//Gosree:frozn // want `SAFE007: .* is not a gosree directive`
func NearMissTypo() *Config { return nil }

func InParamList(p *Config /*gosree:frozen*/) {} // want `SAFE007: //gosree:frozen cannot be written inside a parameter list`

func InParamListRO(p *Config /*gosree:ro*/) {} // want `SAFE007: //gosree:ro cannot be written inside a parameter list`

func Locals() {
	c := &Config{Host: "localhost"}
	//gosree:frozen
	frozen := c
	_ = frozen

	//gosree:frozen wrongName // want `SAFE007: //gosree:frozen names "wrongName", which does not match any variable declared or assigned here`
	other := &Config{}
	_ = other

	//gosree:frozen // want `SAFE007: //gosree:frozen must be on a function declaration, variable declaration, or assignment statement`
	if true {
	}
}
