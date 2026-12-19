package as

//gosree:autosync
type Valid struct {
	x int
}

//gosree:autosync extra // want `SAFE007: //gosree:autosync takes no arguments`
type WithArgs struct {
	x int
}

//gosree:autosync
//gosree:autosync // want `SAFE007: //gosree:autosync repeats the autosync already on Dup`
type Dup struct {
	x int
}

//gosree:autosync // want `SAFE007: //gosree:autosync must be in a type declaration's doc comment`
func NotAType() {}

// gosree:autosync // want `SAFE007: "// gosree:autosync" is not a gosree directive`
type NearMissSpace struct{}

//gosree:autosyc // want `SAFE007: unknown directive //gosree:autosyc \(did you mean //gosree:autosync\?`
type NearMissTypo struct{}
