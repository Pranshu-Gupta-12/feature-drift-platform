package delivery

// The ONLY synthetic Slack and PagerDuty credentials of this module's tests
// (SP-39). They are not real: the Slack host is never contacted (provider
// lock) and the routing key is a fixed pattern of 32 characters.

const (
	synthSlackPath   = "/services/TSYNTH0001/BSYNTH0001/synthetictokenvalue0001"
	synthSlackURL    = "https://hooks.slack.com" + synthSlackPath
	synthRoutingKey  = "synthPDkey000000000000000000test" // 32 characters
	synthAlertID     = "0b8e9f6a-3c1d-4e2f-9a7b-1c2d3e4f5a6b"
	synthNotifID     = "6f1e2d3c-4b5a-4968-8776-655443322110"
	synthLoopbackURL = "https://127.0.0.1:%s" + synthSlackPath
)
