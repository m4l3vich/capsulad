package ui

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
	"capsulad/installer/internal/release"
)

func (m *model) key(k tea.KeyMsg) (bool, tea.Cmd) {
	s := k.String()
	// Screens taller than the terminal scroll as whole-body pages; screens with
	// their own cursor keep up/down for selection.
	if m.screen != screenWorking {
		switch s {
		case "pgup":
			m.scrollBy(-m.pageStep())
			return true, nil
		case "pgdown":
			m.scrollBy(m.pageStep())
			return true, nil
		case "home":
			if m.screen != screenConfirm {
				m.scroll = 0
				return true, nil
			}
		case "end":
			if m.screen != screenConfirm {
				m.scroll = 1 << 20
				return true, nil
			}
		}
	}
	if handled, cmd := m.buttonsKey(s); handled {
		return true, cmd
	}
	if (s == "up" || s == "down") && m.focusedInput() != nil && m.moveTextFocus(s == "up") {
		return true, nil
	}

	switch m.screen {
	case screenHostKey:
		switch s {
		case "y", "Y", "enter":
			m.hostKey.reply <- true
			m.hostKey = nil
			m.screen = m.prevScreen
			m.status = m.cat.statusHostKeyPinned
		case "n", "N", "esc":
			m.hostKey.reply <- false
			m.hostKey = nil
			m.screen = m.prevScreen
			m.status = m.cat.statusHostKeyRefused
		}
		return true, nil

	case screenAbort:
		switch s {
		case "up", "k", "down", "j":
			m.abortIx = 1 - m.abortIx
		case "y", "Y":
			return true, m.stopAndQuit()
		case "enter", " ":
			if m.abortIx == 1 {
				return true, m.stopAndQuit()
			}
			m.screen = m.prevScreen
		case "n", "N", "esc":
			m.screen = m.prevScreen
		}
		return true, nil

	case screenDevice:
		switch s {
		case "up", "k":
			if m.devFocus == 0 {
				m.langSelect.nav(k)
			} else {
				before := m.productSelect.index()
				m.productSelect.nav(k)
				if m.productSelect.index() == before {
					m.devFocus = 0
					m.langSelect.selectIndex(len(m.langSelect.items) - 1)
				}
			}
		case "down", "j":
			if m.devFocus == 0 {
				before := m.langSelect.index()
				m.langSelect.nav(k)
				if m.langSelect.index() == before {
					m.devFocus = 1
					m.productSelect.selectIndex(0)
				}
			} else {
				before := m.productSelect.index()
				m.productSelect.nav(k)
				if m.productSelect.index() == before {
					m.focusNextButton()
				}
			}
		case "left", "h":
			if m.devFocus == 1 {
				m.devFocus = 0
				m.langSelect.selectIndex(len(m.langSelect.items) - 1)
			}
		case "right", "l":
			if m.devFocus == 0 {
				m.devFocus = 1
				m.productSelect.selectIndex(0)
			} else {
				m.focusNextButton()
			}
		case "enter", " ":
			m.applyDeviceSelection()
		case "esc", "q":
			return true, tea.Quit
		}
		return true, nil

	case screenFirmware:
		switch s {
		case "up", "k", "down", "j":
			before := m.firmwareSelect.index()
			m.firmwareSelect.nav(k)
			if (s == "down" || s == "j") && m.firmwareSelect.index() == before {
				m.focusButtons()
			}
		case "enter", " ":
			m.firmwareIx = m.firmwareSelect.index()
			if m.firmwareIx == 1 {
				m.firmware = device.FirmwareAlpine
			} else {
				m.firmware = device.FirmwareStock
			}
		case "esc":
			m.screen = screenDevice
			m.devFocus = 1
		}
		return true, nil

	case screenAddress:
		if m.firmware == device.FirmwareStock {
			if m.addrEditing {
				switch s {
				case "tab":
					m.addrEditing = false
					m.addrInput.Blur()
					if len(m.adbDevices) > 0 {
						m.adbSelect.selectIndex(0)
					}
					return true, nil
				case "enter":
					if strings.TrimSpace(m.addrInput.Value()) == "" {
						m.status = m.cat.statusAddressEmpty
						return true, nil
					}
					m.status = ""
					m.addrEditing = false
					m.addrInput.Blur()
					m.usbTransport = false
					return true, m.startOp(opPrepare)
				case "esc":
					m.addrEditing = false
					m.addrInput.Blur()
					m.status = ""
					return true, nil
				}
				return false, nil
			}
			switch s {
			case "up", "k", "down", "j":
				before := m.adbSelect.index()
				m.adbSelect.nav(k)
				if (s == "down" || s == "j") && m.adbSelect.index() == before {
					m.focusButtons()
				}
			case "enter", " ":
				m.selectADBRow(m.adbSelect.index())
				if m.useTCPRow() {
					m.addrEditing = true
					m.addrInput.Focus()
				}
			case "r":
				return true, m.startADBDiscovery()
			case "esc":
				m.addrEditing = false
				m.addrInput.Blur()
				if m.fatCapsula {
					// Fat Capsula has no separate firmware choice: stock is
					// the only supported image, so Back returns to the
					// product/language picker rather than an unsupported
					// Firmware screen.
					m.screen = screenDevice
					m.devFocus = 1
				} else {
					m.screen = screenFirmware
				}
				return true, nil
			}
			return true, nil
		}
		if s == "enter" {
			if strings.TrimSpace(m.addrInput.Value()) == "" {
				m.status = m.cat.statusAddressEmpty
				return true, nil
			}
			if m.sshPassInput.Value() == "" && strings.TrimSpace(m.sshKeyInput.Value()) == "" {
				m.status = m.cat.statusAlpineCreds
				return true, nil
			}
			m.status = ""
			return true, m.startOp(opPrepare)
		}
		if s == "tab" || s == "shift+tab" {
			if s == "tab" {
				m.fieldIx = (m.fieldIx + 1) % 4
			} else {
				m.fieldIx = (m.fieldIx + 3) % 4
			}
			return true, nil
		}
		if s == "esc" {
			m.screen = screenFirmware
			return true, nil
		}
		return false, nil

	case screenConfirm:
		if m.passEditing {
			switch s {
			case "enter", "tab":
				if !m.captureCustomPassword() {
					return true, nil
				}
				return true, nil
			case "esc":
				m.passEditing = false
				m.customPass.Blur()
				m.passMode = passGenerate
				m.passwordReady = true
				m.formIx = m.formRowIndex(rowPassGenerate)
				m.status = ""
				return true, nil
			}
			return false, nil
		}
		rows := m.formRows()
		if len(rows) == 0 {
			return true, nil
		}
		if m.formIx >= len(rows) {
			m.formIx = len(rows) - 1
		}
		if m.formIx < 0 {
			m.formIx = 0
		}
		switch s {
		case "up":
			if m.formIx > 0 {
				m.formIx--
			}
		case "down":
			if m.formIx < len(rows)-1 {
				m.formIx++
			} else {
				m.focusButtons()
			}
		case "home":
			m.formIx = 0
		case "end":
			m.formIx = len(rows) - 1
		case "esc":
			m.screen = screenAddress
			m.status = ""
		case "enter", " ":
			switch rows[m.formIx] {
			case rowPassGenerate:
				m.passMode = passGenerate
				m.passwordReady = true
			case rowPassCustom:
				m.passMode = passCustom
				m.passwordReady = false
				m.passEditing = true
				m.customPass.Focus()
				m.status = m.cat.passCustomHint
			case rowPassKeep:
				m.passMode = passKeep
				m.passwordReady = true
			case rowJingle:
				m.keepJingle = !m.keepJingle
			case rowIdentityAck:
				m.identityAck = !m.identityAck
			case rowForce:
				m.forceInstall = !m.forceInstall
			}
		}
		return true, nil

	case screenReview:
		switch s {
		case "up", "down", "left", "right":
			m.focusButtons()
			return true, nil
		case "enter", "i":
			m.status = ""
			return true, m.beginDeploy()
		case "esc":
			m.screen = screenConfirm
			m.status = ""
		}
		return true, nil

	case screenKeptPassword:
		switch s {
		case "ctrl+e":
			// Explicit alternate mode: the next value is canonical padded
			// standard Base64, so CR, LF, NUL, tabs and invalid UTF-8 can be
			// supplied without ordinary input ever being decoded.
			m.keepEncoded = !m.keepEncoded
			if m.keepEncoded {
				m.keepPass.CharLimit = maxKeptPasswordInputChars
				m.status = m.cat.keptPassEncodedLabel
			} else {
				m.keepPass.CharLimit = install.MaxRetainedPasswordBytes
				m.status = ""
			}
			m.keepPass.SetValue("")
			return true, nil
		case "enter":
			raw := m.keepPass.Value()
			if raw == "" {
				m.status = m.cat.statusKeptPassRequired
				return true, nil
			}
			pw := raw
			if m.keepEncoded {
				decoded, err := decodeEncodedRetainedPassword(raw)
				if err != nil {
					m.status = m.cat.statusKeptPassEncodedInvalid
					return true, nil
				}
				pw = decoded
			} else if strings.ContainsAny(raw, "\r\n") {
				m.status = m.cat.statusKeptPassLineBreak
				return true, nil
			}
			if pw == "" {
				m.status = m.cat.statusKeptPassRequired
				return true, nil
			}
			if len(pw) > install.MaxRetainedPasswordBytes {
				m.status = fmt.Sprintf(m.cat.statusKeptPassEncodedTooLong, len(pw), install.MaxRetainedPasswordBytes)
				return true, nil
			}
			m.retainedPass = pw
			m.resetKeptPasswordInput()
			m.status = ""
			return true, m.startOp(opDeploy)
		case "esc":
			m.resetKeptPasswordInput()
			m.screen = screenReview
			m.status = ""
		}
		return false, nil

	case screenWorking:
		if s == "l" {
			m.showLog = !m.showLog
			return true, nil
		}
		if !m.showLog && (s == "up" || s == "down" || s == "left" || s == "right") {
			m.focusButtons()
			return true, nil
		}
		if m.showLog && (s == "pgup" || s == "pgdown" || s == "up" || s == "down") {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(k)
			return true, cmd
		}
		if s == "esc" {
			m.prevScreen = screenWorking
			m.abortIx = 0
			m.screen = screenAbort
		}
		return true, nil

	case screenShowPassword:
		switch s {
		case "up", "down", "left", "right":
			m.focusButtons()
			return true, nil
		case "c":
			if m.chosenPassword() != "" {
				m.copied = true
				return true, tea.Printf("%s", osc52(m.chosenPassword()))
			}
		case "n":
			// The applied custom password must survive opening the change
			// screen; otherwise the UI would later claim it kept the old one.
			if m.passMode == passCustom && m.customPass.Value() != "" {
				m.generated = m.customPass.Value()
				m.passMode = passGenerate
			}
			m.customPass.SetValue("")
			m.pendingPass = ""
			m.status = ""
			m.screen = screenChangePassword
			return true, nil
		case " ":
			m.passwordAcked = !m.passwordAcked
		case "enter":
			if !m.passwordAcked && m.chosenPassword() != "" {
				m.status = m.cat.statusConfirmStored
				return true, nil
			}
			m.screen = screenWorking
			return true, m.startOp(opWiFiStatus)
		}
		return true, nil

	case screenChangePassword:
		switch s {
		case "enter":
			pw := m.customPass.Value()
			if err := install.ValidatePassword(pw); err != nil {
				m.status = m.passwordError(pw, err)
				return true, nil
			}
			m.pendingPass = pw
			m.customPass.SetValue("")
			m.screen = screenWorking
			return true, m.startOp(opChangePassword)
		case "esc":
			m.customPass.SetValue("")
			m.screen = screenShowPassword
		}
		return false, nil

	case screenWiFi:
		total := len(m.networks)
		switch s {
		case "up", "k", "down", "j":
			before := m.wifiSelect.index()
			m.wifiSelect.nav(k)
			if (s == "down" || s == "j") && m.wifiSelect.index() == before {
				m.focusButtons()
			}
		case "enter", " ":
			if total > 0 {
				m.wifiIx = m.wifiSelect.index()
			}
		case "m":
			m.wifiManual = true
			m.screen = screenWiFiManual
		case "r":
			m.screen = screenWorking
			return true, m.startOp(opWiFiStatus)
		case "s":
			m.wifiSkip = true
			m.screen = screenApps
			m.appendLog(m.cat.logWiFiSkipped)
		case "b":
			m.screen = screenShowPassword
		case "esc":
			m.screen = screenShowPassword
		}
		return true, nil

	case screenWiFiPass:
		switch s {
		case "enter":
			ssid := m.selectedSSID()
			if ssid == "" {
				m.status = m.cat.statusNoNetwork
				return true, nil
			}
			m.screen = screenWorking
			return true, m.startWiFiConnect(ssid, m.wifiSecurity, m.wifiPassInput.Value())
		case "esc":
			m.screen = screenWiFi
		}
		return false, nil

	case screenWiFiManual:
		switch s {
		case "ctrl+o":
			m.wifiOpen = !m.wifiOpen
		case "enter":
			ssid := strings.TrimSpace(m.wifiSSIDInput.Value())
			if ssid == "" {
				m.status = m.cat.statusEnterSSID
				return true, nil
			}
			if err := install.ValidateSSID(ssid); err != nil {
				m.status = m.ssidError(ssid)
				if m.status == "" {
					m.status = err.Error()
				}
				return true, nil
			}
			if m.wifiOpen {
				m.wifiSecurity = "open"
				m.screen = screenWorking
				return true, m.startWiFiConnect(ssid, "open", "")
			}
			m.wifiSecurity = ""
			m.wifiPassInput.SetValue("")
			m.screen = screenWiFiPass
			return true, nil
		case "esc":
			m.screen = screenWiFi
		}
		return false, nil

	case screenApps:
		switch s {
		case "up", "k", "down", "j":
			before := m.appsSelect.index()
			m.appsSelect.nav(k)
			m.appIx = m.appsSelect.index()
			if (s == "down" || s == "j") && m.appIx == before {
				m.focusButtons()
			}
		case "enter", " ":
			id := install.Catalogue[m.appIx].ID
			m.appSelected[id] = !m.appSelected[id]
		case "a":
			for _, a := range install.Catalogue {
				m.appSelected[a.ID] = true
			}
		case "n":
			m.appSelected = map[string]bool{}
		case "s":
			m.appSelected = map[string]bool{}
			m.screen = screenWorking
			return true, m.startOp(opApps)
		case "b":
			m.screen = screenWiFi
		case "esc":
			m.screen = screenWiFi
		}
		return true, nil

	case screenMarusia:
		switch s {
		case "enter":
			m.screen = screenWorking
			return true, m.startOp(opMarusiaToken)
		case "esc":
			m.screen = screenSummary
		}
		return false, nil

	case screenSummary:
		switch s {
		case "up", "down", "left", "right":
			m.focusButtons()
			return true, nil
		case "enter", "q", "esc":
			return true, tea.Quit
		}
		return true, nil

	case screenError:
		acts := m.errorActions()
		switch s {
		case "up", "k":
			if m.errIx > 0 {
				m.errIx--
			}
		case "down", "j":
			if m.errIx < len(acts)-1 {
				m.errIx++
			}
		case "enter", " ":
			if m.errIx >= 0 && m.errIx < len(acts) {
				return m.runErrAction(acts[m.errIx].key)
			}
		case "r", "b", "a", "s", "q":
			return m.runErrAction(s)
		}
		return true, nil
	}
	return false, nil
}

// errAction is one selectable recovery step on the error screen.
type errAction struct {
	key   string
	label string
}

// errorActions lists the safe recovery choices for the step that failed. The
// first entry is the primary action and the last is always Quit.
func (m *model) errorActions() []errAction {
	var acts []errAction
	if m.errOp != opNone {
		acts = append(acts, errAction{"r", m.cat.actionRetry})
	}
	switch m.errOp {
	case opWiFiStatus, opWiFiConnect:
		if m.errCanAddr {
			acts = append(acts, errAction{"a", m.cat.actionChangeAddress})
		}
		if m.errCanSkip {
			acts = append(acts, errAction{"s", m.cat.actionSkipWiFi})
		}
	case opApps:
		if m.errCanBack {
			acts = append(acts, errAction{"b", m.cat.actionBackApps})
		}
		if m.errCanSkip {
			acts = append(acts, errAction{"s", m.cat.actionSkipSummary})
		}
	case opMarusiaProbe, opMarusiaToken:
		if m.errCanSkip {
			acts = append(acts, errAction{"s", m.cat.actionSkipSummary})
		}
	default:
		if m.errCanAddr {
			acts = append(acts, errAction{"a", m.cat.actionChangeAddress})
		}
		if m.errCanBack {
			acts = append(acts, errAction{"b", m.cat.actionBack})
		}
	}
	return append(acts, errAction{"q", m.cat.actionQuit})
}

func (m *model) runErrAction(key string) (bool, tea.Cmd) {
	switch key {
	case "r":
		if m.errOp != opNone {
			if m.errOp == opDeploy {
				return true, m.beginDeploy()
			}
			return true, m.startOp(m.errOp)
		}
	case "b":
		if m.errCanBack {
			m.screen = m.backScreen
		}
	case "a":
		if m.errCanAddr {
			m.fieldIx = 0
			m.screen = screenAddress
			m.status = m.cat.statusReenterAddress
		}
	case "s":
		if m.errCanSkip {
			m.screen = screenSummary
		}
	case "q":
		return true, tea.Quit
	}
	return true, nil
}

func isPasswordRow(row formRow) bool {
	return row == rowPassGenerate || row == rowPassCustom || row == rowPassKeep
}

func passwordRowIndex(row formRow) int {
	switch row {
	case rowPassGenerate:
		return 0
	case rowPassCustom:
		return 1
	case rowPassKeep:
		return 2
	}
	return 0
}

func (m *model) captureCustomPassword() bool {
	pw := m.customPass.Value()
	if err := install.ValidatePassword(pw); err != nil {
		m.status = m.passwordError(pw, err)
		return false
	}
	m.passwordReady = true
	m.passEditing = false
	m.customPass.Blur()
	m.status = m.cat.passwordCaptured
	return true
}

// formRows lists the focusable rows of the options form in display order.
func (m *model) formRows() []formRow {
	rows := []formRow{rowPassGenerate, rowPassCustom}
	if m.authState.Configured {
		rows = append(rows, rowPassKeep)
	}
	rows = append(rows, rowJingle)
	if m.identityRequired {
		rows = append(rows, rowIdentityAck)
	}
	if m.space != nil && !m.space.OK {
		rows = append(rows, rowForce)
	}
	return rows
}

func (m *model) formRowIndex(k formRow) int {
	for i, r := range m.formRows() {
		if r == k {
			return i
		}
	}
	return 0
}

// formValidation checks the choices before moving to the installation summary.
// It moves the cursor to the row that needs attention.
func (m *model) formValidation() string {
	if m.passMode == passCustom && !m.passwordReady {
		m.formIx = m.formRowIndex(rowPassCustom)
		return m.cat.statusCustomRequired
	}
	if m.identityRequired && !m.identityAck {
		m.formIx = m.formRowIndex(rowIdentityAck)
		return m.cat.statusIdentityRequired
	}
	if m.space != nil && !m.space.OK && !m.forceInstall {
		m.formIx = m.formRowIndex(rowForce)
		return m.cat.statusSpaceRequired
	}
	return ""
}

// passwordError localises the two cheap preconditions install enforces.
func (m *model) passwordError(pw string, err error) string {
	if len(pw) < install.MinCustomPasswordLength {
		return fmt.Sprintf(m.cat.errPasswordShortFormat, install.MinCustomPasswordLength)
	}
	if strings.ContainsAny(pw, "\r\n") {
		return m.cat.errPasswordNewline
	}
	return err.Error()
}

// ssidError localises install.ValidateSSID's conditions.
func (m *model) ssidError(ssid string) string {
	switch {
	case strings.TrimSpace(ssid) == "":
		return m.cat.errSSIDEmpty
	case strings.HasPrefix(ssid, "-"):
		return fmt.Sprintf(m.cat.errSSIDStartsDashFormat, ssid)
	case hasControl(ssid):
		return m.cat.errSSIDControl
	}
	return ""
}

func (m *model) platformLabel(p device.Platform) string {
	if s, ok := m.cat.platformLabels[p]; ok {
		return s
	}
	return p.Label()
}

func (m *model) appName(a install.App) string {
	if meta, ok := m.appMeta[a.ID]; ok && strings.TrimSpace(meta.Name) != "" {
		return meta.Name
	}
	return a.Name
}

func (m *model) appDescription(a install.App) string {
	// Package metadata is single-language; the Russian catalogue is a
	// translation overlay on top of it. English uses the package text first.
	if m.lang == langRU {
		if s, ok := m.cat.appDescriptions[a.ID]; ok && s != "" {
			return s
		}
	}
	if meta, ok := m.appMeta[a.ID]; ok && strings.TrimSpace(meta.Description) != "" {
		return meta.Description
	}
	if s, ok := m.cat.appDescriptions[a.ID]; ok {
		return s
	}
	return a.Description
}

func (m *model) appResultName(r install.AppResult) string {
	if meta, ok := m.appMeta[r.ID]; ok && strings.TrimSpace(meta.Name) != "" {
		return meta.Name
	}
	return r.Name
}

func (m *model) recoveryAdvice(address, apSSID, apHint string) string {
	var b strings.Builder
	fmt.Fprintf(&b, m.cat.recoveryAddressFormat+"\n", address)
	b.WriteString(m.cat.recoveryWait + "\n")
	if apSSID != "" {
		fmt.Fprintf(&b, m.cat.recoveryNetworkFormat+"\n", apSSID)
	}
	if apHint != "" {
		fmt.Fprintf(&b, m.cat.recoveryHintFormat+"\n", apHint)
	} else {
		b.WriteString(m.cat.recoveryPasswordNote + "\n")
	}
	fmt.Fprintf(&b, m.cat.recoveryPortalFormat+"\n", "http://192.168.4.1")
	b.WriteString(m.cat.recoveryRetry)
	return b.String()
}

func (m *model) selectedSSID() string {
	if m.wifiManual {
		return strings.TrimSpace(m.wifiSSIDInput.Value())
	}
	if m.wifiIx >= 0 && m.wifiIx < len(m.networks) {
		return m.networks[m.wifiIx].SSID
	}
	return ""
}

func (m *model) chosenPassword() string {
	switch m.passMode {
	case passKeep:
		return ""
	case passCustom:
		return m.customPass.Value()
	default:
		return m.generated
	}
}

func osc52(s string) string {
	return "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(s)) + "\x07"
}

// maxKeptPasswordInputChars is the canonical padded standard Base64 length of
// the largest released credential: ceil(1024/3)*4 == 1368 characters.
const maxKeptPasswordInputChars = 1368

// resetKeptPasswordInput clears the single-line retained-password prompt and
// returns it to ordinary (non-decoded) mode.
func (m *model) resetKeptPasswordInput() {
	m.keepEncoded = false
	m.keepPass.CharLimit = install.MaxRetainedPasswordBytes
	m.keepPass.SetValue("")
	m.keepPass.Blur()
}

// decodeEncodedRetainedPassword parses the explicit Base64 mode. It requires
// canonical padded standard Base64 and returns the exact bytes, including
// invalid UTF-8 that v1.0.0 accepted. Ordinary prompt input never reaches it.
func decodeEncodedRetainedPassword(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty encoded password")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil {
		return "", err
	}
	if base64.StdEncoding.EncodeToString(decoded) != raw {
		return "", errors.New("encoded password is not canonical padded standard base64")
	}
	return string(decoded), nil
}

// deferPasswordReplacement reports whether a newly chosen password must wait
// until after the health gate. Every replacement on a configured device is
// deferred: a release label is not proof of the credential format, so a
// rollback must still find the old password instead of a record the previous
// binary cannot read.
func deferPasswordReplacement(configured bool, mode passwordMode) bool {
	return configured && mode != passKeep
}

// beginDeploy prompts for the retained v1.0.0 password when the upgrade must
// verify and migrate it, then starts the deployment. A retry after a migration
// failure already holds the value and proceeds directly.
func (m *model) beginDeploy() tea.Cmd {
	if m.migration.Needed && m.migration.Configured && m.passMode == passKeep &&
		m.retainedPass == "" {
		m.resetKeptPasswordInput()
		m.status = ""
		m.screen = screenKeptPassword
		return nil
	}
	return m.startOp(opDeploy)
}

func (m *model) startOp(kind opKind) tea.Cmd {
	// Device discovery is advisory even when it is retried from an error
	// screen: it must not claim busy or a working screen that another
	// operation may own.
	if kind == opDiscoverADB {
		m.op = opNone
		m.screen = screenAddress
		m.status = ""
		return m.startADBDiscovery()
	}
	m.busy = true
	m.showLog = false
	m.op = kind
	m.opStart = time.Now()
	m.screen = screenWorking
	m.status = m.opLabel(kind)
	m.progress = ""
	var cmd tea.Cmd
	switch kind {
	case opPrepare:
		m.resetInstallSteps()
		cmd = m.prepareCmd()
	case opDeploy:
		m.resetDeploySteps()
		cmd = m.deployCmd()
	case opWiFiStatus, opWiFiConnect:
		if len(m.steps) != 4 {
			m.resetSetupSteps()
		}
		if kind == opWiFiConnect {
			m.markSetup(0, stepActive, m.cat.opWiFiConnect)
			cmd = m.wifiConnectCmd(m.selectedSSID(), m.wifiSecurity, m.wifiPassInput.Value())
		} else {
			m.markSetup(0, stepActive, m.cat.opWiFiStatus)
			cmd = m.wifiStatusCmd()
		}
	case opApps:
		if len(m.steps) != 4 {
			m.resetSetupSteps()
		}
		if m.wifiSkip {
			m.markSetup(0, stepSkipped, "")
		} else {
			m.markSetup(0, stepDone, "")
		}
		m.markSetup(1, stepActive, m.cat.opApps)
		cmd = m.appsCmd()
	case opMarusiaProbe, opMarusiaToken:
		if len(m.steps) != 4 {
			m.resetSetupSteps()
		}
		m.markSetup(0, stepDone, "")
		m.markSetup(1, stepDone, "")
		m.markSetup(2, stepActive, m.cat.opMarusia)
		if kind == opMarusiaProbe {
			cmd = m.marusiaCmd("")
		} else {
			cmd = m.marusiaCmd(m.marusiaToken.Value())
		}
	case opChangePassword:
		m.steps = nil
		cmd = m.changePasswordCmd()
	}
	if cmd == nil {
		return m.spinner.Tick
	}
	return tea.Batch(m.spinner.Tick, cmd)
}

func (m *model) startWiFiConnect(ssid, security, pass string) tea.Cmd {
	m.showLog = false
	if len(m.steps) != 4 {
		m.resetSetupSteps()
	}
	m.markSetup(0, stepActive, m.cat.opWiFiConnect)
	m.busy = true
	m.op = opWiFiConnect
	m.opStart = time.Now()
	m.screen = screenWorking
	m.status = m.cat.connectingWiFi
	return tea.Batch(m.spinner.Tick, m.wifiConnectCmd(ssid, security, pass))
}

func (m *model) opLabel(kind opKind) string {
	switch kind {
	case opPrepare:
		return m.cat.opPrepare
	case opDiscoverADB:
		return m.cat.opDiscoverADB
	case opDeploy:
		return m.cat.opDeploy
	case opWiFiStatus:
		return m.cat.opWiFiStatus
	case opWiFiConnect:
		return m.cat.opWiFiConnect
	case opApps:
		return m.cat.opApps
	case opMarusiaProbe, opMarusiaToken:
		return m.cat.opMarusia
	case opChangePassword:
		return m.cat.opChangePassword
	}
	return m.cat.opWorking
}

func selectAppProvider(core release.Provider, apps release.AppsProvider, appsErr error, explicit bool) (release.Provider, error) {
	if appsErr != nil {
		if explicit {
			return nil, appsErr
		}
		return core, nil
	}
	return release.NewCombinedProvider(core, apps), nil
}

func requireFatCapsulaBundle(selected bool, manifest *release.Manifest) error {
	if !selected {
		return nil
	}
	if manifest == nil {
		return errors.New("Fat Capsula requires a release manifest with a fat-capsula-stock bundle")
	}
	if _, ok := manifest.Firmwares[string(device.PlatformFatCapsulaStock)]; !ok {
		return errors.New("the selected release has no Fat Capsula bundle; use an offline release tree that includes fat-capsula-stock")
	}
	return nil
}

func (m *model) prepareCmd() tea.Cmd {
	opts := m.opts
	firmware := m.firmware
	usbTransport := m.usbTransport && m.firmware == device.FirmwareStock
	usbTransportID := m.usbTransportID
	addr := strings.TrimSpace(m.addrInput.Value())
	if usbTransport {
		addr = m.usbSerial
	}
	user := m.sshUserInput.Value()
	pass := m.sshPassInput.Value()
	key := strings.TrimSpace(m.sshKeyInput.Value())
	fatCapsula := m.fatCapsula
	ctx := m.ctx
	logf := m.logFunc()
	progress := m.progressFunc()
	stepf := m.stepFunc()
	cat := m.cat
	prompt := m.hostKeyPrompt
	return func() tea.Msg {
		res := opDoneMsg{kind: opPrepare}
		stepf(stepRelease, stepActive, cat.detailRelease)
		if addr == "" {
			res.err = errors.New("device address is required")
			return res
		}

		var provider release.Provider
		if opts.ArtifactsDir != "" {
			coreProvider, manifest, err := release.OfflineProvider(opts.ArtifactsDir)
			if err != nil {
				res.err = err
				return res
			}
			if err := requireFatCapsulaBundle(fatCapsula, manifest); err != nil {
				res.err = err
				return res
			}
			logf("offline release %s from %s", manifest.Version, opts.ArtifactsDir)
			provider = coreProvider
			appManifest, err := release.LoadAppsFile(filepath.Join(opts.ArtifactsDir, release.AppsFile))
			if err == nil {
				logf("offline app channel %s", appManifest.Version)
				provider = release.NewCombinedProvider(coreProvider, release.NewLocalAppsProvider(opts.ArtifactsDir, appManifest))
			} else if !os.IsNotExist(err) {
				res.err = err
				return res
			}
			if meta, err := release.LoadAppsMetaFile(filepath.Join(opts.ArtifactsDir, release.AppsMetaFile)); err == nil {
				res.appMeta = meta.Apps
			} else if !os.IsNotExist(err) {
				logf("app metadata unavailable (%v); using built-in descriptions", err)
			}
		} else {
			f := release.NewFetcher(releaseBase(opts), opts.CacheDir)
			f.Log = logf
			f.Progress = func(label string, done, total int64) { progress(label, done, total) }
			logf("fetching the release manifest from %s", f.ManifestURL())
			manifest, err := f.FetchManifest(ctx)
			if err != nil {
				res.err = err
				return res
			}
			if err := requireFatCapsulaBundle(fatCapsula, manifest); err != nil {
				res.err = err
				return res
			}
			logf("release %s", manifest.Version)
			coreProvider := release.NewRemoteProvider(f, manifest)

			appFetcher := release.NewFetcher(appsBase(opts), opts.CacheDir)
			appFetcher.Log = logf
			appFetcher.Progress = func(label string, done, total int64) { progress(label, done, total) }
			logf("fetching the app channel from %s", appFetcher.AppsURL())
			appManifest, appErr := appFetcher.FetchAppsManifest(ctx)
			var appProvider release.AppsProvider
			if appErr == nil {
				logf("app channel %s", appManifest.Version)
				appProvider = release.NewRemoteAppsProvider(appFetcher, appManifest)
				if meta, found, err := appFetcher.FetchAppsMeta(ctx); err != nil {
					logf("app metadata unavailable (%v); using built-in descriptions", err)
				} else if found {
					res.appMeta = meta.Apps
				}
			}
			provider, err = selectAppProvider(coreProvider, appProvider, appErr, opts.AppsURL != "" || opts.AppsTag != "")
			if err != nil {
				res.err = err
				return res
			}
			if appErr != nil {
				logf("app channel unavailable (%v); using apps embedded in the core release", appErr)
			}
		}

		stepf(stepRelease, stepDone, "")
		stepf(stepConnect, stepActive, cat.detailConnect)

		var dev device.Device
		switch firmware {
		case device.FirmwareAlpine:
			known, err := device.LoadKnownHosts(filepath.Join(opts.ConfigDir, "known_hosts.json"))
			if err != nil {
				res.err = err
				return res
			}
			sshDev := device.NewSSH(addr, user)
			sshDev.Password = pass
			sshDev.KeyPath = key
			sshDev.Known = known
			sshDev.Log = logf
			sshDev.Prompt = prompt
			dev = sshDev
			logf("SSH to %s as %s (host key pinned on first use)", addr, user)
		default:
			var adb *device.ADB
			if usbTransport {
				bound, err := device.NewUSBADB(opts.ADBPath, addr).BindUSBTransport(usbTransportID)
				if err != nil {
					res.err = err
					return res
				}
				adb = bound
				logf("ADB USB transport %s (transport ID %s)", addr, usbTransportID)
			} else {
				adb = device.NewADB(opts.ADBPath, addr)
				logf("ADB network transport to %s", adb.Addr())
			}
			adb.Log = logf
			dev = adb
		}

		err := dev.Connect(ctx)
		if err != nil {
			res.err = err
			return res
		}
		stepf(stepConnect, stepDone, "")
		stepf(stepCheck, stepActive, cat.detailCheck)
		det, err := device.Detect(ctx, dev)
		if err != nil {
			res.err = err
			return res
		}
		logf("detected %s (%s, %s)", det.Platform.Label(), det.Platform, det.Arch)
		if err := device.CheckFirmware(firmware, det.Platform); err != nil {
			res.err = err
			return res
		}
		product := device.ProductMini
		if fatCapsula {
			product = device.ProductFatCapsula
		}
		if err := device.CheckProduct(product, det.Platform); err != nil {
			res.err = err
			return res
		}
		identity, idErr := device.ReadIdentity(ctx, dev)
		if idErr != nil {
			logf("warning: could not read a stable device identity: %v", idErr)
		}
		res.identity = identity
		if identity.Available() {
			logf("device identity: %s", identity)
		} else if dev.Kind() == "adb" {
			logf(m.cat.logNoStableSerial)
		}
		inst, err := install.New(dev, provider, det.Platform, opts.ConfigDir)
		if err != nil {
			res.err = err
			return res
		}
		inst.Log = logf
		if det.Platform.Stock() {
			if err := inst.ReviewStockLayout(ctx); err != nil {
				res.err = err
				return res
			}
		}
		auth, err := inst.AuthStatus(ctx)
		if err != nil {
			logf("could not read the existing admin-password state: %v", err)
		}
		migration, migErr := inst.ProbeCredentialMigration(ctx, auth)
		if migErr != nil {
			logf("could not determine the credential migration state: %v", migErr)
		} else if migration.Needed {
			logf("this upgrade re-hashes the existing administrator password after a successful deployment")
		}
		host := inst.Hostname(ctx)
		res.inst, res.det, res.auth, res.host = inst, det, auth, host
		res.migration = migration
		res.jingle = inst.StartupSoundEnabled(ctx)
		stepf(stepCheck, stepDone, "")

		if det.Platform.Stock() {
			stepf(stepBackup, stepActive, cat.detailBackup)
			b, err := inst.Backup(ctx, addr)
			if err != nil {
				res.err = err
				return res
			}
			res.backup = &b
			stepf(stepBackup, stepDone, "")
			stepf(stepSpace, stepActive, cat.detailSpace)
			check, err := inst.PreflightStock(ctx)
			if err != nil {
				res.err = err
				return res
			}
			res.space = &check
			stepf(stepSpace, stepDone, "")
			if !check.OK {
				apps, _ := inst.InstalledApps(ctx)
				res.appsOff = apps
			}
		} else {
			stepf(stepBackup, stepSkipped, "")
			stepf(stepSpace, stepActive, cat.detailSpace)
			check, err := inst.PreflightAlpine(ctx, nil)
			if err != nil {
				res.err = err
				return res
			}
			res.space = &check
			stepf(stepSpace, stepDone, "")
		}
		return res
	}
}

func (m *model) deployCmd() tea.Cmd {
	inst := m.inst
	if inst == nil {
		return func() tea.Msg {
			return opDoneMsg{kind: opDeploy, err: errors.New("no device session")}
		}
	}
	password := m.chosenPassword()
	mode := m.passMode
	configured := m.authState.Configured
	hostname := m.hostname
	keepJingle := m.keepJingle
	addr := strings.TrimSpace(m.addrInput.Value())
	ctx := m.ctx
	logf := m.logFunc()
	stepf := m.stepFunc()
	prog := m.prog
	cat := m.cat
	expectedIdentity := m.identity
	migration := m.migration
	retained := m.retainedPass

	if configured {
		inst.TLSName = ""
	} else {
		inst.TLSName = hostname
	}

	// A replacement password is written after the health gate on a configured
	// device. Before then the old daemon must remain able to read the
	// credential if the deployment rolls back.
	deferReplacement := deferPasswordReplacement(configured, mode)
	upgradeKeep := configured && mode == passKeep && migration.Needed

	return func() tea.Msg {
		res := opDoneMsg{kind: opDeploy}
		if configured && mode == passKeep {
			logf(m.cat.logKeepingPassword)
		}

		// The migration-only path writes a credential too, so it must verify
		// the peer first, exactly like a deployment.
		if adb, ok := inst.Dev.(*device.ADB); ok && adb.USB {
			if !adb.USBTransportBound() {
				res.err = errors.New("USB session is no longer bound to the reviewed device; go back, rediscover it and prepare a new installation review")
				return res
			}
			if err := adb.Connect(ctx); err != nil {
				res.err = fmt.Errorf("reviewed USB transport is no longer available; go back, rediscover it and prepare a new installation review: %w", err)
				return res
			}
			detected, err := device.Detect(ctx, adb)
			if err != nil {
				res.err = fmt.Errorf("recheck USB board before installation; if disconnected, rediscover the device and prepare a new review: %w", err)
				return res
			}
			if detected.Platform != inst.Platform {
				res.err = fmt.Errorf("USB board changed before installation: expected %s, got %s", inst.Platform, detected.Platform)
				return res
			}
		}
		// ADB has no cryptographic transport identity; check before writes.
		if err := inst.VerifyIdentity(ctx, expectedIdentity); err != nil {
			res.err = err
			return res
		}

		if err := inst.PrepareUSBInstall(ctx); err != nil {
			res.err = err
			return res
		}
		if configured && mode == passKeep {
			if err := inst.VerifyKeptCredentials(ctx); err != nil {
				res.err = err
				return res
			}
		}

		var before install.BeforeLaunch
		apply := func(ctx context.Context) error { return inst.ApplyPassword(ctx, password, hostname, addr) }
		switch {
		case !configured:
			before = apply
		case deferReplacement:
			// Preserve the existing password until rollback is no longer
			// possible; only make sure a certificate exists for the launch.
			before = func(ctx context.Context) error { return inst.EnsureUpgradeCertificate(ctx, hostname, addr) }
		}

		var preflight install.DeployPreflight
		if upgradeKeep {
			preflight = func(ctx context.Context) (bool, error) {
				supported, err := inst.ProbePasswordMigrationCLI(ctx, inst.CLI)
				if err != nil {
					return false, err
				}
				if !supported {
					// The target predates the credential commands. Keep the
					// legacy record rather than guess at a migration.
					return false, nil
				}
				if err := inst.VerifyRetainedPassword(ctx, inst.CLI, retained); err != nil {
					return false, err
				}
				return true, nil
			}
		}

		inst.Progress = func(phase install.DeployPhase, detail string) {
			if prog != nil {
				prog.Send(deployPhaseMsg{phase: phase, detail: detail})
			}
		}
		stepf(stepPrepare, stepActive, cat.detailPrepare)
		// Credentials are created before the detached launch: a fresh daemon
		// only opens its HTTPS listener when they exist at startup.
		dep, err := inst.DeployWithPreflight(ctx, before, preflight)
		res.deploy = &dep
		if dep.Launched && !dep.Unconfirmed {
			// The worker published a terminal result, so it has stopped its
			// deployer child. Keep the device lock through HTTPS verification
			// and any credential write, then release it on every return path.
			// A failure below still leaves the deployment installed, but the
			// next retry runs a full deployment again rather than trusting
			// stale migration-only state.
			defer func() {
				relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
				defer cancel()
				if relErr := inst.ReleaseDeployment(relCtx); relErr != nil {
					logf("deployment lock was not released safely: %v", relErr)
				}
			}()
		}
		if err != nil {
			if errors.Is(err, install.ErrRetainedPasswordRejected) {
				res.retainedRejected = true
			}
			res.err = err
			return res
		}
		if err := inst.VerifyIdentity(ctx, expectedIdentity); err != nil {
			if dep.CredentialsApplied {
				err = fmt.Errorf("%w (credentials were written before the deployment)", err)
			}
			res.err = err
			return res
		}
		fp, err := inst.WaitHealthy(ctx)
		if err != nil {
			if dep.CredentialsApplied {
				res.err = fmt.Errorf("credentials were written before the deployment, but the Web UI health check failed: %w", err)
			} else {
				res.err = err
			}
			return res
		}
		res.fingerprint = fp
		stepf(stepWait, stepDone, "")
		stepf(stepVerify, stepDone, "")
		stepf(stepFinish, stepActive, cat.detailFinish)

		if deferReplacement {
			if err := inst.SetPasswordInstalled(ctx, password); err != nil {
				res.err = fmt.Errorf("%w; the deployment succeeded and the device is healthy, and the previous password is still in place. Retry the upgrade; the deployment will run again", err)
				return res
			}
		}
		if upgradeKeep {
			if !dep.MigrationSupported {
				logf(m.cat.logMigrationUnavailable)
			} else if err := inst.MigrateRetainedPassword(ctx, retained); err != nil {
				res.err = fmt.Errorf("%w; the deployment is complete and the existing password still works. Retry the upgrade; the deployment will run again", err)
				return res
			} else {
				res.migrated = true
			}
		}
		if err := inst.SetStartupSound(ctx, keepJingle); err != nil {
			// The deployment and the credential are complete. An older bundle
			// may not have the settings command at all, and a transient
			// failure must not send the user away from the password they need:
			// report the preference separately and continue.
			res.startupSoundErr = err
			logf("warning: the deployment succeeded but the startup jingle preference was not saved: %v", err)
		}
		stepf(stepFinish, stepDone, "")
		res.deployed = true
		return res
	}
}

func (m *model) wifiStatusCmd() tea.Cmd {
	inst := m.inst
	ctx := m.ctx
	logf := m.logFunc()
	return func() tea.Msg {
		res := opDoneMsg{kind: opWiFiStatus}
		w, err := inst.WiFiStatus(ctx)
		if err != nil {
			res.err = err
			return res
		}
		res.wifi = w
		if w.Connected() {
			logf(m.cat.logWiFiConnectedFormat, w.SSID, w.IPAddress)
			return res
		}
		if !w.Available {
			logf(m.cat.logWiFiUnavailableFormat, w.Detail)
			return res
		}
		if !w.ScanSupported {
			logf(m.cat.logNoScanManual)
			return res
		}
		nets, err := inst.WiFiScan(ctx)
		if err != nil {
			logf(m.cat.logScanFailedFormat, err)
			return res
		}
		res.networks = nets
		return res
	}
}

func (m *model) wifiConnectCmd(ssid, security, pass string) tea.Cmd {
	inst := m.inst
	ctx := m.ctx
	return func() tea.Msg {
		res := opDoneMsg{kind: opWiFiConnect}
		w, err := inst.WiFiConnect(ctx, ssid, security, pass)
		res.wifi = w
		res.err = err
		return res
	}
}

func (m *model) appsCmd() tea.Cmd {
	inst := m.inst
	ctx := m.ctx
	selected := map[string]bool{}
	for id, on := range m.appSelected {
		selected[id] = on
	}
	return func() tea.Msg {
		res := opDoneMsg{kind: opApps}
		if !inst.Platform.Stock() {
			ids := make([]string, 0, len(selected))
			for id, on := range selected {
				if on {
					ids = append(ids, id)
				}
			}
			check, err := inst.PreflightAlpine(ctx, ids)
			res.space = &check
			if err != nil {
				res.err = err
				return res
			}
			if !check.OK {
				res.err = fmt.Errorf("not enough free space for the selected apps: %s available, %s required",
					install.BytesLabel(check.AvailableBytes), install.BytesLabel(check.RequiredBytes))
				return res
			}
		}
		results, err := inst.InstallApps(ctx, selected)
		res.results = results
		res.err = err
		return res
	}
}

func (m *model) marusiaCmd(token string) tea.Cmd {
	inst := m.inst
	ctx := m.ctx
	kind := opMarusiaProbe
	if token != "" {
		kind = opMarusiaToken
	}
	return func() tea.Msg {
		res := opDoneMsg{kind: kind}
		got, err := inst.Marusia(ctx, token)
		res.marusia = got
		res.err = err
		return res
	}
}

func (m *model) changePasswordCmd() tea.Cmd {
	inst := m.inst
	ctx := m.ctx
	password := m.pendingPass
	return func() tea.Msg {
		res := opDoneMsg{kind: opChangePassword}
		res.err = inst.AuthSetPassword(ctx, password)
		return res
	}
}

func (m *model) handleOpDone(msg opDoneMsg) (tea.Model, tea.Cmd) {
	wasAbort := m.screen == screenAbort
	model, cmd := m.applyOpDone(msg)
	// A step can finish while the user is deciding whether to stop. Keep the
	// result rather than silently yanking them back to the stop dialog.
	if msg.kind != opDiscoverADB && wasAbort && msg.err == nil && m.screen != screenWorking {
		m.status = m.cat.statusFinishedBeforeStop
	}
	return model, cmd
}

// applyADBDiscovery adopts the result only when it belongs to the newest scan,
// the user is still on the address screen and no other operation is active.
// It never changes the screen: a scan that began before a preparation or a
// navigation must not pull the user back.
func (m *model) applyADBDiscovery(msg opDoneMsg) {
	if msg.adbScanSeq != m.adbScanSeq {
		return
	}
	m.adbScanning = false
	if msg.err != nil {
		m.adbErr = msg.err.Error()
		if m.busy || m.screen != screenAddress || m.addrEditing {
			return
		}
		m.status = fmt.Sprintf(m.cat.adbScanFailedFormat, msg.err)
		return
	}
	if m.busy || m.screen != screenAddress || m.addrEditing {
		// Do not replace devices or a typed manual address under an active
		// operation or while the user is editing.
		return
	}
	m.adbDevices = msg.adbDevices
	m.adbErr = ""
	m.status = ""
	if len(m.adbDevices) == 0 {
		m.addrRow = 0
		m.addrEditing = true
		m.addrInput.Focus()
		return
	}
	row := 0
	for i, d := range m.adbDevices {
		if d.State == device.ADBConnected && device.IsVKCapsula(d.Platform) {
			row = i
			break
		}
	}
	m.selectADBRow(row)
}

func (m *model) applyOpDone(msg opDoneMsg) (tea.Model, tea.Cmd) {
	// Discovery is advisory and never owns the busy flag, the status line or
	// the working screen. Handle it separately so a delayed scan cannot end a
	// preparation that started after it.
	if msg.kind == opDiscoverADB {
		m.applyADBDiscovery(msg)
		return m, nil
	}
	m.busy = false
	m.opStart = time.Time{}
	m.status = ""
	m.progress = ""
	if msg.inst != nil {
		m.inst = msg.inst
	}
	if msg.err != nil {
		switch msg.kind {
		case opApps:
			// Keep the per-app results visible; a partial install is never hidden.
			m.appResults = msg.results
			m.appError = msg.err.Error()
		case opDeploy:
			if msg.deploy != nil {
				m.deploy = msg.deploy
				m.deployTail = msg.deploy.Log
			}
			if msg.fingerprint != "" {
				m.fingerprint = msg.fingerprint
			}
			if msg.retainedRejected {
				m.retainedPass = ""
				m.resetKeptPasswordInput()
			} else if msg.err != nil && errors.Is(msg.err, install.ErrCredentialMigration) {
				// A migration may reject the plaintext itself; do not retry
				// the same value silently.
				m.retainedPass = ""
				m.resetKeptPasswordInput()
			}
		}
		m.showError(msg)
		return m, nil
	}
	switch msg.kind {
	case opPrepare:
		m.det = msg.det
		m.authState = msg.auth
		m.keepJingle = msg.jingle
		m.migration = msg.migration
		m.deployWarning = ""
		// A new review is a new device state: never carry a retained password
		// from an earlier review.
		m.retainedPass = ""
		m.resetKeptPasswordInput()
		m.backup = msg.backup
		m.space = msg.space
		m.spaceApps = msg.appsOff
		m.hostname = msg.host
		m.identity = msg.identity
		m.identityRequired = msg.inst != nil && msg.inst.Dev.Kind() == "adb" && !msg.identity.Available()
		m.identityAck = false
		if m.generated == "" {
			p, err := install.GeneratePassword(install.GeneratedPasswordLength)
			if err != nil {
				m.errText = err.Error()
				m.errOp = opNone
				m.screen = screenError
				return m, nil
			}
			m.generated = p
		}
		if m.authState.Configured {
			m.passMode = passKeep
		} else {
			m.passMode = passGenerate
		}
		m.passwordReady = true
		m.passEditing = false
		m.formIx = 0
		m.forceInstall = false
		m.appMeta = msg.appMeta
		m.appResults = nil
		m.appError = ""
		m.marusia = install.MarusiaResult{}
		m.wifiSkip = false
		m.completeSteps()
		m.screen = screenConfirm
	case opDeploy:
		m.deploy = msg.deploy
		m.fingerprint = msg.fingerprint
		m.deployWarning = ""
		if msg.startupSoundErr != nil {
			m.deployWarning = fmt.Sprintf("%s\n%s",
				fmt.Sprintf(m.cat.warningStartupSoundFormat, msg.startupSoundErr),
				m.cat.warningStartupSoundHint)
		}
		if msg.deployed {
			m.migration.Needed = false
			m.migration.Recover = false
		}
		m.retainedPass = ""
		m.resetKeptPasswordInput()
		m.passwordAcked = false
		m.copied = false
		m.completeSteps()
		m.screen = screenShowPassword
	case opWiFiStatus:
		m.wifi = msg.wifi
		m.networks = msg.networks
		m.wifiIx = 0
		if msg.wifi.Connected() {
			m.screen = screenApps
			return m, nil
		}
		m.screen = screenWiFi
	case opWiFiConnect:
		m.wifi = msg.wifi
		m.completeSteps()
		m.screen = screenApps
	case opApps:
		m.appResults = msg.results
		m.appError = ""
		m.completeSteps()
		if m.space == nil && msg.space != nil {
			m.space = msg.space
		}
		if m.appSelected["org.capsulad.marusia"] {
			return m, m.startOp(opMarusiaProbe)
		}
		m.screen = screenSummary
	case opMarusiaProbe:
		m.marusia = msg.marusia
		if msg.marusia.Skipped {
			m.screen = screenMarusia
			m.focusField()
			return m, nil
		}
		m.screen = screenSummary
	case opMarusiaToken:
		m.marusia = msg.marusia
		m.completeSteps()
		m.screen = screenSummary
	case opChangePassword:
		m.generated = m.pendingPass
		m.pendingPass = ""
		m.passMode = passGenerate
		m.customPass.SetValue("")
		m.passwordAcked = false
		m.copied = false
		m.screen = screenShowPassword
	}
	return m, nil
}

func (m *model) showError(msg opDoneMsg) {
	m.applyStepperError()
	m.errText = msg.err.Error()
	m.errOp = msg.kind
	m.errIx = 0
	m.status = ""
	m.progress = ""
	m.errCanBack = false
	m.errCanSkip = false
	m.errCanAddr = false
	switch msg.kind {
	case opPrepare, opDiscoverADB:
		m.backScreen = screenAddress
		m.errCanBack = true
	case opDeploy:
		m.backScreen = screenReview
		m.errCanBack = true
		m.errCanAddr = true
	case opWiFiStatus, opWiFiConnect:
		m.backScreen = screenWiFi
		m.errCanSkip = true
		m.errCanAddr = true
	case opApps:
		m.backScreen = screenApps
		m.errCanBack = true
		m.errCanSkip = true
	case opMarusiaProbe, opMarusiaToken:
		m.backScreen = screenMarusia
		m.errCanSkip = true
	case opChangePassword:
		m.backScreen = screenChangePassword
		m.errCanBack = true
	}
	m.screen = screenError
}

func releaseBase(opts Options) string {
	if opts.ReleaseURL != "" {
		return release.NormalizeBaseURL(opts.ReleaseURL)
	}
	return release.DefaultBaseURL(opts.ReleaseTag)
}

func appsBase(opts Options) string {
	if opts.AppsURL != "" {
		return release.NormalizeBaseURL(opts.AppsURL)
	}
	return release.DefaultAppsBaseURL(opts.AppsTag)
}
