package open

import (
	"open-agent/pkg/healthevent"
	"open-agent/pkg/rdsevent"
)

// startAWSEventCollectors starts the collectors that poll AWS for events.
// section returns features.openAgent.<name> as the configuration manager
// holds it now (nil when absent). Each collector reads its own section before
// every round and calls neither AWS nor DNS unless it says enabled: true.
func startAWSEventCollectors(section func(name string) map[string]interface{}, home string) {
	rdsevent.Start(func() map[string]interface{} { return section(rdsevent.SectionName) }, home)
	healthevent.Start(func() map[string]interface{} { return section(healthevent.SectionName) }, home)
}
