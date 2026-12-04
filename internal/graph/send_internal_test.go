package graph

import "testing"

func TestUploadURLsStayOnGraphAndExchange(t *testing.T) {
	c := NewClient(DefaultURL, StaticToken("t"), nil)
	for link, ok := range map[string]bool{
		"https://outlook.office.com/api/v2.0/Users('x')/Messages('y')/AttachmentSessions('z')?authtoken=a": true,
		"https://outlook.office365.com/api/v2.0/x":                                                         true,
		"https://graph.microsoft.com/v1.0/x":                                                               true,
		"https://GRAPH.microsoft.com/v1.0/x":                                                               true,
		"http://outlook.office.com/api":                                                                    false,
		"https://outlook.office.com.evil.example/api":                                                      false,
		"https://evil.example/upload":                                                                      false,
		"https://user@outlook.office.com/api":                                                              false,
		"https://outlook.office.com:8443/api":                                                              false,
		"/relative":                                                                                        false,
		"":                                                                                                 false,
	} {
		if c.uploadURL(link) != ok {
			t.Errorf("%q: %v", link, !ok)
		}
	}
}
