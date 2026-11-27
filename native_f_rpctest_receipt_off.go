//go:build !rpctest

package main

import "net/http"

func (*rpcServer) mountDevBTCNativeFRegistration(*http.ServeMux) {}
