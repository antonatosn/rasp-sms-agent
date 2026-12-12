package transport

// ModemSnapshot represents the exported identity and live telemetry of a single USB modem.
type ModemSnapshot struct {
	ModemKey     string `json:"modem_key"`
	TTYPath      string `json:"tty_path"`
	USBVID       string `json:"usb_vid"`
	USBPID       string `json:"usb_pid"`
	USBProduct   string `json:"usb_product"`
	USBPath      string `json:"usb_path"`
	IMSI         string `json:"imsi"`
	IMEI         string `json:"imei"`
	ICCID        string `json:"iccid"`
	MSISDN       string `json:"msisdn"`
	CPIN         string `json:"cpin"`
	NetCode      string `json:"net_code"`
	NetName      string `json:"net_name"`
	NetworkState string `json:"network_state"`
	CSQRSSI      *int   `json:"csq_rssi"`
	Signal       *int   `json:"signal"`
	SignalDBm    *int   `json:"signal_dbm"`
	SimUsed      int    `json:"sim_used"`
	SimSize      int    `json:"sim_size"`
	ModemState   string `json:"modem_state"`
	Ready        bool   `json:"ready"`
}

// HostInfo describes the edge host running the Go agent.
type HostInfo struct {
	AgentID      string `json:"agent_id"`
	Label        string `json:"label,omitempty"`
	Hostname     string `json:"hostname"`
	MachineID    string `json:"machine_id"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
	LocalIP      string `json:"local_ip"`
	UptimeSec    int64  `json:"uptime_sec"`
}

// RegisterRequest is sent to POST /api/agents/register using an enrollment token.
type RegisterRequest struct {
	AgentID      string `json:"agent_id,omitempty"`
	Label        string `json:"label,omitempty"`
	Hostname     string `json:"hostname"`
	MachineID    string `json:"machine_id"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
	LocalIP      string `json:"local_ip"`
}

// RegisterResponse is returned by POST /api/agents/register.
type RegisterResponse struct {
	OK       bool   `json:"ok"`
	AgentID  string `json:"agent_id"`
	APIKey   string `json:"api_key"`
	WSURL    string `json:"ws_url"`
	HTTPBase string `json:"http_base"`
	Detail   string `json:"detail,omitempty"`
}

// EventAck is sent by the server to confirm durable persistence of an event_id.
type EventAck struct {
	Type         string `json:"type"`
	EventID      string `json:"event_id"`
	OK           bool   `json:"ok"`
	InboxID      int    `json:"inbox_id,omitempty"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ServerCommand represents a command dispatched from the main server to the agent.
type ServerCommand struct {
	Type                  string `json:"type"`
	CmdID                 string `json:"cmd_id"`
	ModemKey              string `json:"modem_key,omitempty"`
	Destination           string `json:"destination,omitempty"`
	Text                  string `json:"text,omitempty"`
	Unicode               bool   `json:"unicode,omitempty"`
	RequestDeliveryReport bool   `json:"request_delivery_report,omitempty"`
	Command               string `json:"command,omitempty"`
	Cmd                   string `json:"cmd,omitempty"`
	Code                  string `json:"code,omitempty"`
	TimeoutMs             int    `json:"timeout_ms,omitempty"`
	Hard                  bool   `json:"hard,omitempty"`
}

// CommandResult is the reply sent back for a ServerCommand.
type CommandResult struct {
	Type     string          `json:"type"`
	CmdID    string          `json:"cmd_id"`
	ModemKey string          `json:"modem_key,omitempty"`
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	Message  string          `json:"message,omitempty"`
	Response string          `json:"response,omitempty"`
	TPMRs    []int           `json:"tpmrs,omitempty"`
	UDHRef   int             `json:"udh_ref,omitempty"`
	Parts    int             `json:"parts,omitempty"`
	Deleted  int             `json:"deleted,omitempty"`
	SimUsed  int             `json:"sim_used,omitempty"`
	SimSize  int             `json:"sim_size,omitempty"`
	Found    int             `json:"found,omitempty"`
	Modems   []ModemSnapshot `json:"modems,omitempty"`
}

// SmsReceivedEvent carries an assembled inbound SMS requiring server ACK before AT+CMGD.
type SmsReceivedEvent struct {
	Type       string `json:"type"`
	EventID    string `json:"event_id"`
	ModemKey   string `json:"modem_key"`
	IMSI       string `json:"imsi"`
	Sender     string `json:"sender"`
	Text       string `json:"text"`
	ReceivedAt string `json:"received_at"`
	Coding     string `json:"coding"`
	SMSC       string `json:"smsc"`
	ClassCode  int    `json:"class_code"`
	PartsCount int    `json:"parts_count"`
	SimSlots   []int  `json:"sim_slots,omitempty"`
}

// DeliveryReportEvent carries a carrier +CDS or stored Status_Report PDU.
type DeliveryReportEvent struct {
	Type           string `json:"type"`
	EventID        string `json:"event_id"`
	ModemKey       string `json:"modem_key"`
	IMSI           string `json:"imsi"`
	TPMR           int    `json:"tpmr"`
	Destination    string `json:"destination"`
	StatusText     string `json:"status_text"`
	DeliveryStatus int    `json:"delivery_status"`
	SMSCDateTime   string `json:"smsc_datetime"`
	SimSlots       []int  `json:"sim_slots,omitempty"`
}

// CallRingEvent reports an incoming call (+CLIP / RING) that was auto-hung up.
type CallRingEvent struct {
	Type     string `json:"type"`
	ModemKey string `json:"modem_key"`
	IMSI     string `json:"imsi"`
	Caller   string `json:"caller"`
	Action   string `json:"action"`
}

// ATLogEvent forwards a live worker/AT console line to the main server.
type ATLogEvent struct {
	Type       string `json:"type"`
	ModemKey   string `json:"modem_key"`
	Line       string `json:"line"`
	ModemState string `json:"modem_state,omitempty"`
}

// InventoryEvent reports the full list of currently attached modems on this agent host.
type InventoryEvent struct {
	Type   string          `json:"type"`
	Host   HostInfo        `json:"host"`
	Modems []ModemSnapshot `json:"modems"`
}

// TelemetryEvent carries periodic host + all-modem telemetry.
type TelemetryEvent struct {
	Type      string          `json:"type"`
	UptimeSec int64           `json:"uptime_sec"`
	LocalIP   string          `json:"local_ip"`
	Modems    []ModemSnapshot `json:"modems"`
}

// ModemAttachedEvent notifies hotplug attachment of a single modem.
type ModemAttachedEvent struct {
	Type  string        `json:"type"`
	Modem ModemSnapshot `json:"modem"`
}

// ModemDetachedEvent notifies hotplug removal or serial failure of a modem.
type ModemDetachedEvent struct {
	Type     string `json:"type"`
	ModemKey string `json:"modem_key"`
	TTYPath  string `json:"tty_path"`
	Reason   string `json:"reason"`
}
