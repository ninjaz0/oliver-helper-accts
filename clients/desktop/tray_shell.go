//go:build darwin || windows

package main

import (
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func (s *Shell) requestTrayRefresh() {
	s.queue.push(pushEvent{Event: "tray_refresh"})
}

func (s *Shell) observeTray(r trayReading) {
	if !r.until.IsZero() && platformName == "mac" && !s.core.background().Connected {
		r.unavailable = true
	}
	s.gauge.observe(r)
	s.refreshTray()
}

func (s *Shell) clearGauge() {
	r := &s.gauge.reading
	if !r.until.IsZero() {
		r.until = time.Time{}
		s.refreshTray()
	}
}

func (s *Shell) currentTrayView() trayView {
	s.trayMu.Lock()
	defer s.trayMu.Unlock()
	return s.trayView
}

// Called on the event queue only. Reuse the status item, its attached window,
// tooltip, click handlers and native menu for every frame, including warnings.
func (s *Shell) refreshTray() {
	if s.quitting.Load() {
		return
	}
	enabled := s.bridge.trayPref.get()
	frame, deadline := s.gauge.frame(time.Now(), enabled)
	s.gauge.schedule(deadline, s.requestTrayRefresh)
	status := s.gauge.reading.status
	s.trayMu.Lock()
	changed := s.trayFrame != frame
	if s.trayStatus != status {
		s.trayStatus = status
		if s.tray != nil {
			s.tray.SetTooltip(s.trayTooltip())
		}
	}
	if changed {
		s.trayFrame = frame
		if s.tray != nil {
			s.applyTrayIcons(s.tray, frame)
		}
	}
	if !changed && s.trayView.Serial > 0 && s.trayView.Enabled == enabled {
		s.trayMu.Unlock()
		return
	}
	view := trayView{Serial: s.trayView.Serial + 1, Enabled: enabled, Image: frame.panelImage()}
	s.trayView = view
	s.trayMu.Unlock()
	s.app.Event.Emit("ui:tray-mood", view)
}

func (s *Shell) trayTooltip() string {
	if s.trayStatus != "" {
		return appName + " · " + s.trayStatus
	}
	return appName
}

func (s *Shell) applyTrayIcons(tray *application.SystemTray, frame trayVisual) {
	set := s.trayIcons.get(frame, platformName)
	if set.Template {
		tray.SetTemplateIcon(set.Icon)
	} else {
		tray.SetIcon(set.Icon)
		if set.DarkIcon != nil {
			tray.SetDarkModeIcon(set.DarkIcon)
		}
	}
}
