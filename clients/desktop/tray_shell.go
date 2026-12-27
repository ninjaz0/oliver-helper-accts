//go:build darwin || windows

package main

import (
	"time"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/wailsapp/wails/v3/pkg/application"
)

func (s *Shell) requestTrayRefresh() {
	s.queue.push(pushEvent{Event: "tray_refresh"})
}

func (s *Shell) observeTray(r trayReading) {
	if r.grant != "" && platformName == "mac" && !s.core.background().Connected {
		r.unavailable = true
	}
	s.moods.observe(r, time.Now(), s.bridge.trayPref.get(), reduceTrayMotion)
	s.refreshMood()
}

func (s *Shell) clearMood() {
	r := &s.moods.reading
	if r.grant != "" {
		r.grant = ""
		r.visual.face = brand.Plain
		s.refreshMood()
	}
}

func (s *Shell) currentTrayView() trayView {
	s.trayMu.Lock()
	defer s.trayMu.Unlock()
	return s.trayView
}

// Called on the event queue only. Reuse the status item, its attached window,
// tooltip, click handlers and native menu for every frame, including warnings.
func (s *Shell) refreshMood() {
	if s.quitting.Load() {
		return
	}
	enabled := s.bridge.trayPref.get()
	frame, deadline := s.moods.frame(time.Now(), enabled)
	s.moods.schedule(deadline, s.requestTrayRefresh)
	status := s.moods.reading.status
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
	set, ok := s.trayIcons[frame]
	if !ok {
		set = frame.render(platformName)
		s.trayIcons[frame] = set
	}
	if set.Template {
		tray.SetTemplateIcon(set.Icon)
	} else {
		tray.SetIcon(set.Icon)
		if set.DarkIcon != nil {
			tray.SetDarkModeIcon(set.DarkIcon)
		}
	}
}
