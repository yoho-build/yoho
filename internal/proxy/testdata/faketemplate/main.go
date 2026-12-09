// faketemplate renders a docker --format/-f template the way the Docker CLI
// does, for the fake docker in the proxy package tests. It reads one JSON
// object on stdin and prints the template output followed by a newline.
//
//	faketemplate inspect '<template>'   container inspect object
//	faketemplate ls '<template>'        container ls row
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/template"
)

// inspectObj mirrors the Docker Engine inspect JSON; field names are the
// JSON names, as templates such as {{.Id}} use them.
type inspectObj struct {
	Id    string // Docker's JSON name
	Name  string
	Image string
	State struct {
		Running bool
		Status  string
	}
	Config struct {
		Image  string
		Labels map[string]string
	}
	HostConfig struct {
		PortBindings map[string][]struct {
			HostIp   string
			HostPort string
		}
	}
	NetworkSettings struct {
		Networks map[string]*struct{}
	}
}

type lsObj struct {
	ID     string
	Names  string
	Image  string
	Status string
	State  string
	Labels map[string]string
}

// Label is the ls formatter's label accessor.
func (o lsObj) Label(name string) string { return o.Labels[name] }

// funcs are the Docker CLI template functions (cli/templates).
var funcs = template.FuncMap{
	"json": func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	},
	"split":    strings.Split,
	"join":     strings.Join,
	"title":    func(s string) string { return strings.ToUpper(s[:1]) + s[1:] },
	"lower":    strings.ToLower,
	"upper":    strings.ToUpper,
	"pad":      func(s string, l, r int) string { return strings.Repeat(" ", l) + s + strings.Repeat(" ", r) },
	"truncate": func(s string, n int) string { return s[:min(n, len(s))] },
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: faketemplate inspect|ls TEMPLATE")
		os.Exit(2)
	}
	tmpl, err := template.New("").Funcs(funcs).Parse(os.Args[2])
	if err != nil {
		fmt.Fprintf(os.Stderr, "template parsing error: %v\n", err)
		os.Exit(64)
	}
	dec := json.NewDecoder(os.Stdin)
	var obj any
	switch os.Args[1] {
	case "inspect":
		var o inspectObj
		err = dec.Decode(&o)
		obj = o
	case "ls":
		var o lsObj
		err = dec.Decode(&o)
		obj = o
	default:
		err = fmt.Errorf("unknown object %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := tmpl.Execute(os.Stdout, obj); err != nil {
		fmt.Fprintf(os.Stderr, "template: %v\n", err)
		os.Exit(1)
	}
	fmt.Println()
}
