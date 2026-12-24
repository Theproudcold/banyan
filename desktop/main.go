package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"

	"banyan/desktop/assets"
	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/desktop/internal/ui"
	"banyan/desktop/internal/update"
	"banyan/internal/config"
	"banyan/internal/mcp"
	"github.com/egoist/mygo"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	native "github.com/egoist/mygo/ui"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("Banyan", flag.ContinueOnError)
	stdio := flags.Bool("mcp", false, "运行 MCP 标准输入输出服务")
	configPath := flags.String("config", "", "内核配置文件路径")
	login := flags.Bool("login", false, "从登录启动项打开")
	network := flags.Bool("network-settings", false, "打开网络设置")
	parent := flags.Int("update-parent", 0, "等待更新前的桌面进程退出")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("无法识别启动参数，请使用 --help 查看可用参数")
	}
	paths, err := host.ConfigPaths(*configPath)
	if err != nil {
		return err
	}
	if *stdio {
		return runMCP(paths.Core, *configPath != "")
	}
	if *parent != 0 {
		if err := update.WaitForParent(*parent); err != nil {
			return err
		}
	}
	return runGUI(paths, *login, *network)
}

func buildMCPServer(cfg config.Config, getenv func(string) string) (*mcp.Server, error) {
	if envURL := getenv("BANYAN_HUB_URL"); envURL != "" && envURL != cfg.HubURL {
		cfg.HubURL = envURL
		cfg.HubPin, cfg.BridgeAddr, cfg.BridgeRegions = "", "", nil
	}
	cfg.Token = cmp.Or(getenv("BANYAN_TOKEN"), cfg.Token)
	cfg.TLSCA = cmp.Or(getenv("BANYAN_TLS_CA"), cfg.TLSCA)
	server, err := mcp.NewWithConfig(cfg, os.Stderr)
	if err != nil {
		return nil, err
	}
	server.SetOffload(cfg.Offload)
	return server, nil
}

func runMCP(path string, explicit bool) error {
	cfg, err := config.Load(path)
	if err != nil && (explicit || !errors.Is(err, os.ErrNotExist)) {
		return fmt.Errorf("无法读取内核配置 %s：%w", path, err)
	}
	server, err := buildMCPServer(cfg, os.Getenv)
	if err != nil {
		return fmt.Errorf("无法启动 MCP 服务，请检查主机地址与 Token：%w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := server.Serve(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func runGUI(paths host.Paths, fromLogin, openNetwork bool) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	mygo.App.SetName("Banyan")
	mygo.App.SetLanguages("zh-Hans")
	var app *ui.App
	var store *state.AppStore
	var tray *ui.Tray
	var focusPending, quitting, allowQuit bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mygo.App.OnSecondInstance(func(args []string, _ string) {
		for _, arg := range args {
			if arg == "--network-settings" {
				if app == nil {
					openNetwork = true
				} else if !quitting {
					app.OpenNetworkSettings()
				}
				break
			}
		}
		if app == nil {
			focusPending = true
		} else if !quitting {
			app.Show()
		}
	})
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}
	mygo.App.WhenReady(func() {
		logger := state.RuntimeLogger(paths.Core)
		store = state.New(paths, logger)
		store.SetWindowVisible(false)
		var saveWindow func()
		exit := func() {
			quitting = true
			saveWindow()
			cancel()
			go func() {
				store.Close()
				mygo.RunOnMain(func() {
					if tray != nil {
						tray.Close()
					}
					allowQuit = true
					mygo.App.Quit()
				})
			}()
		}
		app = ui.New(store, exit, loginSetter(paths.Core))
		app.SetLoginLaunch(fromLogin)
		if openNetwork {
			app.OpenNetworkSettings()
		}
		prefs, _ := paths.LoadDesktop()
		mygo.Theme.SetSource(ui.ThemeSource(prefs.Theme))
		areas := windowWorkAreas()
		bounds := host.ClampWindowBounds(prefs.Window, areas)
		var position *mygo.Point
		if len(areas) > 0 || (prefs.Window.Width > 0 && prefs.Window.Height > 0) {
			position = &mygo.Point{X: bounds.X, Y: bounds.Y}
		}
		window := mygo.NewWindow(mygo.WindowOptions{
			Title: "Banyan", Width: bounds.Width, Height: bounds.Height, Position: position, Maximized: bounds.Maximized,
			MinWidth: host.MinWindowWidth, MinHeight: host.MinWindowHeight,
			TitleBarStyle:   mygo.TitleBarHiddenInset,
			BackgroundColor: theme.WindowBackground, Hidden: true, Content: native.View(app.View),
		})
		window.SetWindowButtonsTheme(ui.ThemeSource(prefs.Theme))
		saveWindow = trackWindow(window, store, bounds)
		if err := window.SetIcon(assets.AppIcon); err != nil {
			logger.Printf("应用图标加载失败：%v", err)
		}
		var trayErr error
		tray, trayErr = ui.NewTray(app)
		if trayErr != nil {
			logger.Printf("系统托盘不可用：%v", trayErr)
		}
		app.Attach(ctx, window, tray, trayErr != nil)
		if focusPending {
			app.Show()
		}
		window.OnClose(func(e *mygo.CloseEvent) {
			if allowQuit {
				return
			}
			e.PreventDefault()
			if quitting {
				return
			}
			if tray != nil && store.Snapshot().Prefs.CloseToTray {
				saveWindow()
				window.Hide()
				return
			}
			app.RequestExit()
		})
		mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
			if !allowQuit {
				e.PreventDefault()
				app.RequestExit()
			}
		})
	})
	err := mygo.App.Run()
	cancel()
	if store != nil {
		store.Close()
	}
	return err
}
