package winnode

import "strings"

// TrayView is what the tray app shows for a state (err: the status page did not answer).
type TrayView struct {
	Icon     string // online | waiting | offline
	Status   string
	Relay    string
	Code     string // pairing code to show and copy
	PanelURL string
}

func NewTrayView(st *State, err error) TrayView {
	if err != nil || st == nil {
		return TrayView{Icon: "offline", Status: "Offline (the node service is not running)"}
	}
	v := TrayView{Icon: "waiting"}
	n := st.Node
	switch {
	case st.Phase == PhaseError:
		v.Icon, v.Status = "offline", "Problem: "+st.Message
	case st.Phase == PhaseImporting || st.Phase == PhaseBooting || st.Phase == PhaseStarting:
		v.Status = "Setting up"
	case st.Phase == PhaseStopping:
		v.Icon, v.Status = "offline", "Stopping"
	case st.Online():
		v.Icon, v.Status = "online", "Online"
	case n != nil && n.Phase == "pairing":
		v.Status = "Waiting to be paired"
	case n != nil && n.Phase == "setup":
		v.Status = "Needs a Panel address (open the status page)"
	case n != nil && n.Phase == "connecting":
		v.Icon, v.Status = "offline", "Offline (connecting to the Panel)"
	default:
		v.Icon, v.Status = "offline", "Offline"
	}
	if n != nil {
		if n.Phase == "pairing" {
			v.Code = n.PairingCode
		}
		if n.PanelURL != "" {
			v.PanelURL = strings.TrimRight(n.PanelURL, "/")
		}
		if n.Relay != nil {
			v.Relay = n.Relay.Provider + " (" + n.Relay.State + ")"
		}
	}
	if len(v.Status) > 100 {
		v.Status = v.Status[:100] + "…"
	}
	return v
}
