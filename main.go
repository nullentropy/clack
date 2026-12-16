// Command clack is a Slack desktop client built on caution
//
//	go run . -native         # asks for Slack tokens the first time
//	go run . -demo -native   # offline workspace, no tokens
//	go run . stream          # print messages as JSON lines
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/nullentropy/caution"
	"github.com/nullentropy/caution/native"
	"github.com/nullentropy/clack/chat"
)

var packaged bool

func main() {
	if cmd, gui, fail := dispatch(os.Args[1:]); fail {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(1)
	} else if !gui {
		os.Exit(runCLI(cmd, os.Args[2:]))
	}
	nativeFlag := flag.Bool("native", false, "open as a desktop window instead of serving HTTP")
	addr := flag.String("addr", ":8787", `listen address: ":8787" or "unix:/path.sock"`)
	demo := flag.Bool("demo", false, "use the offline demo workspace instead of Slack")
	chatter := flag.Duration("chatter", 8*time.Second, "demo: gap between messages from other members (0 for none)")
	dir := flag.String("config", configDir(), "directory for settings.json and the lists of conversations open in clack")
	debug := flag.Bool("debug", false, "log each live event from Slack")
	flag.Parse()
	addrSet := false
	flag.Visit(func(f *flag.Flag) { addrSet = addrSet || f.Name == "addr" })

	a := &app{dir: *dir, debug: *debug}
	win := &windowSaver{a: a}
	a.quit = func() {
		win.flush()
		os.Exit(0)
	}
	if !*demo {
		startUpdates(a, win.flush)
		a.hub = &hub{}
		if err := a.hub.serve(streamSock(*dir)); err != nil {
			log.Printf("stream: %v", err)
		}
	}
	if *demo {
		store := chat.NewStore(&chat.Demo{Chatter: *chatter}, *dir)
		ctx, stop := context.WithCancel(context.Background())
		if err := store.Start(ctx); err != nil {
			log.Fatal(err)
		}
		a.use(store, stop)
	} else if t := a.tokens(); t.UserToken != "" || t.AppToken != "" {
		a.connect(t, false)
	}

	http.HandleFunc("/files/", a.serveFile)
	serveFonts()
	caution.ServeClient()
	if *nativeFlag || native.InBundle() || packaged && !addrSet {
		saved, err := loadSettings(a.settingsPath())
		if err != nil {
			log.Printf("settings: %v", err)
		}
		w, h := windowSize(saved)
		a.trafficLights = runtime.GOOS == "darwin"
		a.appMenu = runtime.GOOS == "darwin"
		err = native.Run(a.mount, native.Options{
			Title: "clack", W: w, H: h, Maximized: saved.Maximized,
			OnWindow: win.note, MaxFPS: animationFPS, AppID: "clack",
			CustomTitlebar: a.trafficLights,
		})
		win.flush()
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Printf("clack on http://localhost%s", *addr)
	log.Fatal(caution.Serve(*addr, a.mount))
}

// animationFPS caps animation-only repaints; input and patches still paint at once
const animationFPS = 30
