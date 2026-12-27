package main

import (
	"strings"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
)

//kakera:buildvar
var buildVersion = "v0.1.0"

//kakera:buildvar
var buildCommit = "none"

//kakera:buildvar
var buildTime = "unknown"

func rpcBuildVersion() string {
	v := strings.TrimSpace(buildVersion)
	if v == "" || v == "dev" {
		return aria2rpc.DefaultBuildVersion
	}
	return aria2rpc.DefaultBuildVersion + "+" + v
}

func apiBuildVersion() string {
	v := strings.TrimSpace(buildVersion)
	if v == "" || v == "dev" {
		return api.DefaultBuildVersion
	}
	return v
}
