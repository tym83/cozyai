package main

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func TestChartApprovalFlagAndPrivateEnvironment(t *testing.T) {
	chart, err := os.ReadFile("../../charts/cozyai-platform/templates/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`--auto-approve-[a-z-]+`).Find(chart)
	if len(match) == 0 {
		t.Fatal("chart approval flag missing")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{string(match) + "=false", string(match) + "=true", "--help"} {
		t.Run(mode, func(t *testing.T) {
			// #nosec G204 -- relaunch only this Go test executable with a fixed helper test selector.
			command := exec.CommandContext(t.Context(), executable, "-test.run=^TestControllerFlagHelper$")
			command.Env = append(os.Environ(), "COZYAI_FLAG_HELPER="+mode, "VALKEY_URL=redis://:private-flag-sentinel@localhost:6379")
			output, err := command.CombinedOutput()
			if strings.Contains(string(output), "private-flag-sentinel") {
				t.Fatal("environment credential exposed by flag help")
			}
			if err != nil {
				t.Fatalf("controller rejects chart/help flag %s: %v", mode, err)
			}
		})
	}
}

func TestControllerFlagHelper(_ *testing.T) {
	mode := os.Getenv("COZYAI_FLAG_HELPER")
	if mode == "" {
		return
	}
	os.Args = []string{"controller", mode, "--version"}
	if err := run(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
