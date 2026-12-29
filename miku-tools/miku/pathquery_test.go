package miku

import (
	"flag"
	"testing"

	"mikutool/config"
)

func TestPathqueryClientIP(t *testing.T) {
	const (
		defaultIP = "114.230.94.166"
		pcdn      = "192.0.2.1:8080"
	)
	tests := []struct {
		name string
		args []string
		pcdn string
		want string
	}{
		{name: "explicit IP", args: []string{"-ip", "198.51.100.1"}, pcdn: pcdn, want: "198.51.100.1"},
		{name: "explicit IP matches default", args: []string{"-ip=" + defaultIP}, pcdn: pcdn, want: defaultIP},
		{name: "omitted IP uses PCDN", pcdn: pcdn, want: "192.0.2.1"},
		{name: "local without IP keeps default", args: []string{"-local"}, want: defaultIP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flags := flag.CommandLine
			t.Cleanup(func() { flag.CommandLine = flags })
			flag.CommandLine = flag.NewFlagSet(t.Name(), flag.ExitOnError)
			conf := config.Config{Args: append([]string{"pathquery"}, tt.args...)}
			conf.ParseConsole()

			got, err := pathqueryClientIP(&conf, tt.pcdn)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("X-Real-IP = %q, want %q", got, tt.want)
			}
		})
	}
}
