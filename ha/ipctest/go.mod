module github.com/router-for-me/CLIProxyAPI/v8/ha/ipctest

go 1.26.10

require (
	github.com/router-for-me/CLIProxyAPI/v8 v8.0.0
	github.com/router-for-me/CLIProxyAPI/v8/ha v0.0.0
)

require (
	github.com/sirupsen/logrus v1.9.4 // indirect
	golang.org/x/sys v0.49.0 // indirect
)

replace github.com/router-for-me/CLIProxyAPI/v8 => ../..

replace github.com/router-for-me/CLIProxyAPI/v8/ha => ..
