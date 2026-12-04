package assets

import _ "embed"

//go:embed tray-ok.png
var TrayOK []byte

//go:embed tray-warn.png
var TrayWarn []byte

//go:embed tray-paused.png
var TrayPaused []byte

//go:embed app.png
var AppIcon []byte

//go:embed brand-mark.svg
var BrandMarkLight []byte

//go:embed brand-mark-dark.svg
var BrandMarkDark []byte
