package wigo

import (
	"container/list"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// List probes in directory
func ListProbesInDirectory(directory string) (probesList *list.List, error error) {

	probesList = new(list.List)

	// List checks directory
	files, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}

	// Return only executables files
	for _, f := range files {
		if !f.IsDir() {
			probesList.PushBack(f.Name())
		}
	}

	return probesList, nil
}

// List probes directories
func ListProbesDirectories() ([]string, error) {

	// List checks directory
	files, err := os.ReadDir(GetLocalWigo().GetConfig().Global.ProbesDirectory)
	if err != nil {
		return nil, err
	}

	// Init array
	subdirectories := make([]string, 0)

	// Return only subdirectories
	for _, f := range files {
		if f.IsDir() {
			subdirectories = append(subdirectories, f.Name())
		}
	}

	return subdirectories, nil
}

// Misc
func Dump(data interface{}) {
	json, _ := json.MarshalIndent(data, "", "   ")
	fmt.Printf("%s\n", string(json))
}

func ToJson(data interface{}) string {
	json, _ := json.MarshalIndent(data, "", "   ")
	return string(json)
}

func StatusToString(status int) string {
	str := "OK"

	if status > 100 && status < 200 {
		str = "INFO"
	} else if status >= 200 && status < 300 {
		str = "WARN"
	} else if status >= 300 && status < 500 {
		str = "CRIT"
	} else if status >= 500 {
		str = "ERROR"
	}

	return str
}

func IsStringInArray(str string, l []string) bool {

	for i := range l {
		if l[i] == str {
			return true
		}
	}

	return false
}

// TerminalSafe blanks the control characters of a string another host chose,
// so only wigocli decides colours and cursor moves.
func TerminalSafe(s string) string {
	return terminalSafe(s, false)
}

func terminalSafe(s string, keepNewlines bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (keepNewlines && r == '\n') {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return ' '
		}
		return r
	}, s)
}

// MakeTerminalSafe blanks the control characters of every string of the tree
// that ends up in a summary.
func (this *Wigo) MakeTerminalSafe() {
	this.Hostname = TerminalSafe(this.Hostname)
	this.Version = TerminalSafe(this.Version)
	this.GlobalMessage = TerminalSafe(this.GlobalMessage)

	if this.LocalHost != nil {
		this.LocalHost.Name = TerminalSafe(this.LocalHost.Name)
		this.LocalHost.Group = TerminalSafe(this.LocalHost.Group)

		if this.LocalHost.Probes != nil {
			for item := range this.LocalHost.Probes.IterBuffered() {
				probe := item.Val.(*ProbeResult)
				probe.Name = TerminalSafe(probe.Name)
				probe.Message = TerminalSafe(probe.Message)
				probe.Version = TerminalSafe(probe.Version)
				probe.ProbeDate = TerminalSafe(probe.ProbeDate)
			}
		}
	}

	if this.RemoteWigos != nil {
		for item := range this.RemoteWigos.IterBuffered() {
			item.Val.(*Wigo).MakeTerminalSafe()
		}
	}
}
