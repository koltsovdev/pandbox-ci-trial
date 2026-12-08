package session

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const failedAPIContextTimeout = 8 * time.Second

// Failed preparation remains terminal. Only the independently assigned API
// metadata may be published; setup execution and cache maintenance stay stopped.
func (c *Controller) materializeFailedAPIContext(record Record, value projectsetup.Preparation) error {
	if c.apiRelay == nil || len(record.APIConnectionIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, failedAPIContextTimeout)
	defer cancel()
	if err := c.refreshAPIContext(ctx, record, &value); err != nil {
		return err
	}
	if value.ContextConfirmed {
		return nil
	}
	return c.publishFailedAPIContext(ctx, record, value)
}

func (c *Controller) publishFailedAPIContext(ctx context.Context, record Record, value projectsetup.Preparation) error {
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return errors.New("API context runtime unavailable")
	}
	sandbox := workspaceIdentity(record)
	identity, err := appRuntime.ProcessIdentity(ctx, agent, sandbox)
	if err != nil {
		return err
	}
	return c.materializeProjectContext(ctx, agent, sandbox, record, value, identity.InstallationID)
}

func (c *Controller) apiContext(ctx context.Context, record Record) ([]appRuntime.ContextAPIConnection, error) {
	result := []appRuntime.ContextAPIConnection{}
	if c.apiRelay == nil {
		return result, nil
	}
	descriptions, err := c.apiRelay.connections.Describe(ctx, record.APIConnectionIDs)
	if err != nil {
		return nil, err
	}
	for _, connection := range descriptions {
		result = append(result, appRuntime.ContextAPIConnection{ID: connection.ID, Name: connection.Name, BaseURL: connection.BaseURL, Documentation: []byte(connection.Documentation), Revision: connection.Revision})
	}
	return result, nil
}

// The existing durable context revision/acknowledgement protocol also owns API
// documentation refresh. A metadata edit neither rebuilds nor changes grants.
func (c *Controller) refreshAPIContext(ctx context.Context, record Record, value *projectsetup.Preparation) error {
	if !value.ContextConfirmed || len(value.ContextPayload) == 0 {
		return nil
	}
	current, err := c.apiContext(ctx, record)
	if err != nil {
		return err
	}
	var previous appRuntime.EnvironmentContext
	if err = json.Unmarshal(value.ContextPayload, &previous); err != nil {
		return err
	}
	if len(current) == 0 && len(previous.APIConnections) == 0 {
		return nil
	}
	if !reflect.DeepEqual(previous.APIConnections, current) {
		value.ContextRevision++
		value.ContextConfirmed = false
		value.ContextPayload = nil
		value.APIRefreshRevision = value.ContextRevision
	}
	return nil
}
