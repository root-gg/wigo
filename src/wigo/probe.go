package wigo

import (
	"encoding/json"
	"errors"
	"github.com/fatih/color"
	"github.com/root-gg/gopentsdb"
	"log"
	"strconv"
	"strings"
	"time"
)

const dateLayout = "2006-01-02T15:04:05.999999 (MST)"

// OpenTSDB
type Put struct {
	Value float64
	Tags  map[string]string
}

type ProbeResult struct {
	Name      string
	Version   string
	Value     interface{}
	Message   string
	ProbeDate string
	Timestamp int64

	// Check interval in seconds this result was produced at, taken from the
	// probes directory the probe was run from. Zero when it comes from a wigo
	// too old to report it.
	Interval int

	Metrics interface{}
	Detail  interface{}

	Status   int
	ExitCode int

	parentHost *Host
}

func NewProbeResultFromJson(name string, ba []byte) (this *ProbeResult) {
	this = new(ProbeResult)

	// Left at zero, a result nobody could read would rank below OK
	// A field of the wrong type is skipped, as it always was, the rest still counts
	var typeErr *json.UnmarshalTypeError
	if err := json.Unmarshal(ba, this); err != nil && !errors.As(err, &typeErr) {
		this = &ProbeResult{Status: 500, Message: "unreadable probe output : " + err.Error(), Detail: string(ba)}
	} else if this.Status < 100 {
		this.Message = "probe reported status " + strconv.Itoa(this.Status) + ", below the scale : " + this.Message
		this.Status = 500
	}

	this.Name = name
	this.ProbeDate = time.Now().Format(dateLayout)
	this.Timestamp = time.Now().Unix()
	this.ExitCode = 0

	this.parentHost = GetLocalWigo().GetLocalHost()

	return
}
func NewProbeResult(name string, status int, exitCode int, message string, detail string) (this *ProbeResult) {
	this = new(ProbeResult)

	this.Name = name
	this.Status = status
	this.ExitCode = exitCode
	this.Message = message
	this.Detail = detail
	this.ProbeDate = time.Now().Format(dateLayout)
	this.Timestamp = time.Now().Unix()

	this.parentHost = GetLocalWigo().GetLocalHost()

	return
}

// Getters
func (this *ProbeResult) GetHost() *Host {
	return this.parentHost
}

// Setters
func (this *ProbeResult) SetHost(h *Host) {
	this.parentHost = h
}

func (this *ProbeResult) GraphMetrics() {

	if GetLocalWigo().GetConfig().OpenTSDB.Enabled {
		for _, put := range this.openTsdbPuts() {
			err := GetLocalWigo().GetOpenTsdb().Put(put)
			if err != nil {
				log.Printf("Error while pushing to OpenTSDB : %s", err)
			}
		}
	}

	return
}

func (this *ProbeResult) openTsdbPuts() (result []*gopentsdb.Put) {
	if puts, ok := this.Metrics.([]interface{}); ok {
		for i := range puts {
			if putTmp, ok := puts[i].(map[string]interface{}); ok {

				// Test if we have value
				var putValue float64
				if _, ok := putTmp["Value"].(float64); ok {
					putValue = putTmp["Value"].(float64)
				} else {
					continue
				}

				// Tags
				putTags := make(map[string]string)
				setOpenTsdbTag(putTags, "hostname", this.GetHost().GetParentWigo().GetHostname())

				// Group ?
				if this.GetHost().Group != "" {
					setOpenTsdbTag(putTags, "group", this.GetHost().Group)
				}

				if tags, ok := putTmp["Tags"].(map[string]interface{}); ok {
					for k, v := range tags {
						if _, ok := v.(string); ok {
							setOpenTsdbTag(putTags, strings.ToLower(k), v.(string))
						}
					}
				}

				for tagk, tagv := range GetLocalWigo().GetConfig().OpenTSDB.Tags {
					setOpenTsdbTag(putTags, tagk, tagv)
				}

				result = append(result, gopentsdb.NewPut(openTsdbName(GetLocalWigo().GetConfig().OpenTSDB.MetricPrefix+"."+this.Name), putTags, putValue))
			}
		}
	}

	return
}

// openTsdbName keeps only what OpenTSDB accepts in a name, so a reported string
// cannot add a field or a line to the put written on the telnet connection.
func openTsdbName(name string) string {
	out := []byte(name)
	for i, c := range out {
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '/'
		if !valid {
			out[i] = '_'
		}
	}

	return string(out)
}

func setOpenTsdbTag(tags map[string]string, key string, value string) {
	key, value = openTsdbName(key), openTsdbName(value)
	if key == "" || value == "" {
		return
	}

	tags[key] = value
}

func (this *ProbeResult) Summary() string {

	red := color.New(color.FgRed).SprintfFunc()
	yellow := color.New(color.FgYellow).SprintfFunc()
	green := color.New(color.FgGreen).SprintfFunc()

	// Name
	summary := "Probe " + this.Name + " : \n\n"

	// Print status
	summary += " Status 	: "
	if this.Status >= 300 {
		summary += red(strconv.Itoa(this.Status)) + "\n"
	} else if this.Status >= 200 {
		summary += yellow(strconv.Itoa(this.Status)) + "\n"
	} else {
		summary += green(strconv.Itoa(this.Status)) + "\n"
	}

	// Message
	summary += " Message 	: " + this.Message + "\n"
	summary += " Last execution	: " + this.ProbeDate + "\n\n"

	// Detail
	if this.Detail != nil {
		summary += " Detail : \n"
		summary += terminalSafe(ToJson(this.Detail), true) + "\n\n"
	}

	return summary
}
