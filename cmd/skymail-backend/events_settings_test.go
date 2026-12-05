package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/skylab-kulubu/skykit-go/events"
)

func eventsEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestEventsSettingsOffByDefault(t *testing.T) {
	for _, raw := range []string{"", "false", " false "} {
		config, err := eventsSettingsFromEnv(eventsEnv(map[string]string{eventsEnabledEnv: raw, events.HostEnv: "ignored", events.TLSEnv: "yes"}))
		if err != nil || config.Enabled {
			t.Fatalf("%q: %+v %v", raw, config.Enabled, err)
		}
		// Off reads nothing else: no broker, no user, no TLS setting.
		if config.Broker != (events.Broker{}) {
			t.Fatalf("%q: read the broker settings while off", raw)
		}
	}
}

func TestEventsSettingsOn(t *testing.T) {
	config, err := eventsSettingsFromEnv(eventsEnv(map[string]string{
		eventsEnabledEnv: "true", events.HostEnv: "rabbitmq", events.UsernameEnv: "skymail_a", events.PasswordEnv: " s3cret pass ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	b := config.Broker
	if !config.Enabled || b.Host != "rabbitmq" || b.Port != events.DefaultPort || b.Vhost != events.DefaultVhost ||
		b.Username != "skymail_a" || b.Password != " s3cret pass " || b.ConnectionName != "skymail-backend" || b.TLS {
		t.Fatalf("config = %#v (password kept as given: %v)", config, b.Password == " s3cret pass ")
	}
}

func TestEventsSettingsRefuseWhatTheyCannotRead(t *testing.T) {
	base := map[string]string{eventsEnabledEnv: "true", events.HostEnv: "rabbitmq", events.UsernameEnv: "skymail_a", events.PasswordEnv: "the-password"}
	for name, change := range map[string]map[string]string{
		"flag":          {eventsEnabledEnv: "yes"},
		"no host":       {events.HostEnv: ""},
		"host with url": {events.HostEnv: "amqp://skymail_a:x@rabbitmq"},
		"port":          {events.PortEnv: "0"},
		"no user":       {events.UsernameEnv: " "},
		"no password":   {events.PasswordEnv: ""},
		"TLS flag":      {events.TLSEnv: "on"},
	} {
		values := map[string]string{}
		for k, v := range base {
			values[k] = v
		}
		for k, v := range change {
			values[k] = v
		}
		_, err := eventsSettingsFromEnv(eventsEnv(values))
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		if strings.Contains(err.Error(), "the-password") || strings.Contains(err.Error(), "amqp://") {
			t.Fatalf("%s: the error carries a value: %v", name, err)
		}
	}
}

// The password appears in no summary, whatever verb prints the settings.
func TestEventsSettingsNeverPrintThePassword(t *testing.T) {
	config := eventsSettings{Enabled: true, Broker: events.Broker{Host: "rabbitmq", Port: 5672, Vhost: "skylab", Username: "skymail_a", Password: "hunter2-secret"}}
	for _, text := range []string{config.String(), fmt.Sprintf("%v", config), fmt.Sprintf("%+v", config), fmt.Sprintf("%#v", config), fmt.Sprint(config)} {
		if strings.Contains(text, "hunter2-secret") {
			t.Fatalf("printed the password: %s", text)
		}
	}
	if got := config.String(); got != `on, rabbitmq:5672 vhost "skylab" as "skymail_a"` {
		t.Fatalf("String = %s", got)
	}
	if got := (eventsSettings{}).String(); !strings.Contains(got, "off") || !strings.Contains(got, "SkyMail does not connect") {
		t.Fatalf("off String = %s", got)
	}
}
