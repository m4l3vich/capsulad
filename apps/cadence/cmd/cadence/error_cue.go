package main

import "context"

func (a frameworkAudio) PlayError(ctx context.Context) error {
	return a.client.PlayAssistantError(ctx)
}
