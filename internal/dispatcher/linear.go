package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/linear"
)

// blocksRelation is the type of a Linear issue relation whose issue blocks its
// related issue.
const blocksRelation = "blocks"

// The Linear state types that mean an issue is finished: the poll does not act
// on one, and a blocker in one no longer holds what it blocks. Types rather
// than names are read, since the completed and canceled names differ per team.
const (
	stateTypeCompleted = "completed"
	stateTypeCanceled  = "canceled"
)

// doneStateTypes is stateTypeCompleted and stateTypeCanceled as the GraphQL
// list the delegated filter excludes.
const doneStateTypes = `"` + stateTypeCompleted + `", "` + stateTypeCanceled + `"`

// linearPage is how many issues one page asks for. A workspace holds far more
// issues than one workspace's delegated to a single agent, so the pages are
// walked rather than the first one taken as all of them.
const linearPage = 50

// unstartedStates are the Linear state types of a ticket nobody has begun.
var unstartedStates = []string{"backlog", "unstarted"}

// inProgressStateName is the name of the state a claim moves a ticket into. The
// state's id is read from the ticket's own team, so a team's workflow decides
// it; the name is the one Linear's default workflows give that state.
const inProgressStateName = "In Progress"

// delegatedQuery reads the token's own identity beside the issues delegated to
// it, so a poll cannot act for an agent other than the configured one. An issue
// blocking this one carries its own state type, so a blocker still open can be
// told from a finished one.
const delegatedQuery = `query DelegatedIssues($delegate: ID!, $first: Int, $after: String) {
  viewer {
    id
  }
  issues(
    filter: { delegate: { id: { eq: $delegate } }, state: { type: { nin: [` + doneStateTypes + `] } } }
    first: $first
    after: $after
  ) {
    nodes {
      identifier
      url
      title
      description
      priority
      labels {
        nodes {
          name
        }
      }
      relations {
        nodes {
          type
          relatedIssue {
            identifier
          }
        }
      }
      inverseRelations {
        nodes {
          type
          issue {
            identifier
            state {
              type
            }
          }
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`

// projectIssuesQuery reads the token's own identity beside every issue of the
// named Linear projects, with the milestone each belongs to: a phase's progress
// counts its completed tickets, and a stopped run's ticket closed as completed
// or canceled takes the run off the inbox, so finished issues are read too.
const projectIssuesQuery = `query ProjectIssues($projects: [String!]!, $first: Int, $after: String) {
  viewer {
    id
  }
  issues(
    filter: { project: { name: { in: $projects } } }
    first: $first
    after: $after
  ) {
    nodes {
      id
      identifier
      url
      title
      description
      priority
      labels {
        nodes {
          name
        }
      }
      state {
        type
      }
      createdAt
      updatedAt
      delegate {
        id
      }
      project {
        name
      }
      projectMilestone {
        id
        name
        sortOrder
      }
      inverseRelations {
        nodes {
          type
          issue {
            identifier
            title
            state {
              type
            }
          }
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`

// projectNamesQuery reads the token's own identity beside every Linear project
// the token reads, each as its name alone: the record it feeds offers the names
// to pick from and holds nothing else Linear returns.
const projectNamesQuery = `query ProjectNames($first: Int, $after: String) {
  viewer {
    id
  }
  projects(first: $first, after: $after) {
    nodes {
      name
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`

// delegateMutation delegates one issue to the agent, and reads the delegate
// back: the reply is the only evidence the delegation landed.
const delegateMutation = `mutation DelegateIssue($id: String!, $delegate: String!) {
  issueUpdate(id: $id, input: { delegateId: $delegate }) {
    success
    issue {
      delegate {
        id
      }
    }
  }
}`

// ticketHoldQuery reads one ticket's own id, its project's team and its label
// ids beside the label the hold names, so the label can be added without
// replacing the ticket's other labels.
const ticketHoldQuery = `query TicketHold($id: String!, $name: String!) {
  issue(id: $id) {
    id
    team {
      id
    }
    labels {
      nodes {
        id
        name
      }
    }
  }
  issueLabels(first: 20, filter: { name: { eq: $name } }) {
    nodes {
      id
      name
      team {
        id
      }
    }
  }
}`

// addTicketLabelMutation replaces a ticket's labels with the full list the
// caller read plus the hold, and reads the names back so the move is only
// counted where Linear holds the hold.
const addTicketLabelMutation = `mutation AddTicketLabel($id: String!, $labels: [String!]!) {
  issueUpdate(id: $id, input: { labelIds: $labels }) {
    success
    issue {
      labels {
        nodes {
          name
        }
      }
    }
  }
}`

// ticketStateQuery reads one ticket's own id, its state, the manual order a
// state change rewrites, when it last changed, and its team's workflow states —
// the last so the In Progress state's id is resolved per team rather than carried as a constant.
const ticketStateQuery = `query TicketState($id: String!) {
  issue(id: $id) {
    id
    state {
      id
      name
      type
    }
    sortOrder
    updatedAt
    team {
      states {
        nodes {
          id
          name
          type
        }
      }
    }
  }
}`

// ticketStatesBatch is how many tickets one state read asks for: one aliased
// field per ticket, since the API filters issues by neither their identifier nor
// a list of them.
const ticketStatesBatch = 25

// ticketStatesQuery is one batch's query, and the variables naming each ticket
// beside its alias.
func ticketStatesQuery(tickets []string) (string, map[string]any) {
	declarations := make([]string, len(tickets))
	fields := make([]string, len(tickets))
	variables := make(map[string]any, len(tickets))
	for i, ticket := range tickets {
		declarations[i] = fmt.Sprintf("$id%d: String!", i)
		fields[i] = fmt.Sprintf("  %s: issue(id: $id%d) {\n    state {\n      type\n    }\n    delegate {\n      id\n    }\n  }", ticketStateAlias(i), i)
		variables[fmt.Sprintf("id%d", i)] = ticket
	}
	query := "query TicketStates(" + strings.Join(declarations, ", ") + ") {\n  viewer {\n    id\n  }\n" +
		strings.Join(fields, "\n") + "\n}"
	return query, variables
}

// ticketStateAlias is the field one batch's query gives the ticket at i, which
// the reply is read back by.
func ticketStateAlias(i int) string {
	return fmt.Sprintf("s%d", i)
}

// missingTickets returns the aliases Linear reported not found in a state read
// of n tickets it refused for nothing else, and the data the rest can be read
// from. A refusal naming any field other than a ticket alias is not one: the
// read failed.
func missingTickets(err error, n int) ([]string, json.RawMessage, bool) {
	fields, data, ok := linear.MissingEntities(err)
	if !ok {
		return nil, nil, false
	}
	aliases := make(map[string]bool, n)
	for i := range n {
		aliases[ticketStateAlias(i)] = true
	}
	for _, field := range fields {
		if !aliases[field] {
			return nil, nil, false
		}
	}
	return fields, data, true
}

// setTicketStateMutation moves one ticket to a state, writing its manual order
// back in the same update since a state change rewrites it. The reply carries
// the state and the order read back, so the move is only counted where the
// ticket is found where it was put.
const setTicketStateMutation = `mutation SetTicketState($id: String!, $state: String!, $order: Float!) {
  issueUpdate(id: $id, input: { stateId: $state, sortOrder: $order }) {
    success
    issue {
      state {
        id
      }
      sortOrder
    }
  }
}`

// Linear reads the issues delegated to one Linear agent and the issues of the
// listed projects, delegates a ticket, and moves the tickets a claim starts and
// restores and the merged tickets a poll completes.
type Linear struct {
	Endpoint string
	Tokens   linear.TokenSource
	// Delegate is the agent the poll acts for, the id Linear's viewer query
	// must return for every page, and the delegate a delegation sets.
	Delegate string
	Client   *http.Client
	Page     int
}

// linearState is one issue's workflow state: the type tells a blocker still
// open from a finished one, and the id and name are what a claim's move reads —
// the id it names a team's state by, and the name it resolves that state with.
type linearState struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// linearTicket is one ticket as the state query carries it: Linear's own id for
// it, which the move names, the state it holds, the manual order a state change
// rewrites, when it last changed, and its team's workflow states.
type linearTicket struct {
	ID        string      `json:"id"`
	State     linearState `json:"state"`
	SortOrder float64     `json:"sortOrder"`
	UpdatedAt time.Time   `json:"updatedAt"`
	Team      struct {
		States struct {
			Nodes []linearState `json:"nodes"`
		} `json:"states"`
	} `json:"team"`
}

// linearIssue is one issue as a query's reply carries it; a field the query did
// not ask for stays zero.
type linearIssue struct {
	ID          string `json:"id"`
	Identifier  string `json:"identifier"`
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Priority    int    `json:"priority"`
	Labels      struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	State     linearState `json:"state"`
	CreatedAt time.Time   `json:"createdAt"`
	UpdatedAt time.Time   `json:"updatedAt"`
	Delegate  *struct {
		ID string `json:"id"`
	} `json:"delegate"`
	Project *struct {
		Name string `json:"name"`
	} `json:"project"`
	Milestone *struct {
		ID        string  `json:"id"`
		Name      string  `json:"name"`
		SortOrder float64 `json:"sortOrder"`
	} `json:"projectMilestone"`
	Relations struct {
		Nodes []struct {
			Type         string `json:"type"`
			RelatedIssue struct {
				Identifier string `json:"identifier"`
			} `json:"relatedIssue"`
		} `json:"nodes"`
	} `json:"relations"`
	InverseRelations struct {
		Nodes []struct {
			Type  string `json:"type"`
			Issue struct {
				Identifier string      `json:"identifier"`
				Title      string      `json:"title"`
				State      linearState `json:"state"`
			} `json:"issue"`
		} `json:"nodes"`
	} `json:"inverseRelations"`
}

// linearResponse is one GraphQL reply's data: the viewer proves which agent the
// token reads as, and the issues are one page of what the query asked for.
type linearResponse struct {
	Data struct {
		Viewer struct {
			ID string `json:"id"`
		} `json:"viewer"`
		Issues struct {
			Nodes    []linearIssue `json:"nodes"`
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
		} `json:"issues"`
	} `json:"data"`
}

// projectNamesResponse is one page of the projects' names, with the viewer that
// proves which agent the token reads as.
type projectNamesResponse struct {
	Data struct {
		Viewer struct {
			ID string `json:"id"`
		} `json:"viewer"`
		Projects struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
		} `json:"projects"`
	} `json:"data"`
}

// Delegated returns every issue still delegated to the configured agent,
// excluding the ones in a completed or canceled state. It fails unless the token
// reads as the configured agent, since the filter asks the API about the
// delegate by id and would otherwise return another agent's issues.
func (l Linear) Delegated(ctx context.Context) ([]Issue, error) {
	return l.listIssues(ctx, delegatedQuery, map[string]any{"delegate": l.Delegate})
}

// ProjectIssues returns every issue of the named Linear projects that is not
// canceled, failing unless every page was read and the token reads as the
// configured agent: a partial read would misstate a phase's progress.
func (l Linear) ProjectIssues(ctx context.Context, projects []string) ([]Issue, error) {
	return l.listIssues(ctx, projectIssuesQuery, map[string]any{"projects": projects})
}

// ProjectNames returns the names of the Linear projects the token reads, failing
// unless every page was read and the token reads as the configured agent.
func (l Linear) ProjectNames(ctx context.Context) ([]string, error) {
	var (
		names  []string
		cursor string
	)
	for {
		variables := map[string]any{"first": l.pageSize()}
		if cursor != "" {
			variables["after"] = cursor
		}
		var resp projectNamesResponse
		if err := l.request(ctx, projectNamesQuery, variables, &resp.Data); err != nil {
			return nil, err
		}
		if err := l.checkViewer(resp.Data.Viewer.ID); err != nil {
			return nil, err
		}
		for _, node := range resp.Data.Projects.Nodes {
			names = append(names, node.Name)
		}
		if !resp.Data.Projects.PageInfo.HasNextPage {
			return names, nil
		}
		cursor = resp.Data.Projects.PageInfo.EndCursor
	}
}

// DelegateIssue sets issueID's delegate to the agent this client acts for, and
// fails unless Linear reports the issue delegated to that agent.
func (l Linear) DelegateIssue(ctx context.Context, issueID string) error {
	var resp struct {
		Data struct {
			IssueUpdate struct {
				Success bool `json:"success"`
				Issue   struct {
					Delegate *struct {
						ID string `json:"id"`
					} `json:"delegate"`
				} `json:"issue"`
			} `json:"issueUpdate"`
		} `json:"data"`
	}
	variables := map[string]string{"id": issueID, "delegate": l.Delegate}
	if err := l.request(ctx, delegateMutation, variables, &resp.Data); err != nil {
		return fmt.Errorf("delegating %s: %w", issueID, err)
	}
	delegate := resp.Data.IssueUpdate.Issue.Delegate
	if !resp.Data.IssueUpdate.Success || delegate == nil || delegate.ID != l.Delegate {
		return fmt.Errorf("delegating %s: Linear did not report it delegated to %s", issueID, l.Delegate)
	}
	return nil
}

// HoldTicket adds the owner's hold label to named ticket's labels, keeping
// every label it already carries. A ticket that already carries the hold is
// left alone; one Linear reports without the hold after the update fails,
// so a label that did not land is not counted as held.
func (l Linear) HoldTicket(ctx context.Context, ticketID string) error {
	var read struct {
		Data struct {
			Issue *struct {
				ID   string `json:"id"`
				Team struct {
					ID string `json:"id"`
				} `json:"team"`
				Labels struct {
					Nodes []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
			} `json:"issue"`
			IssueLabels struct {
				Nodes []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
					Team *struct {
						ID string `json:"id"`
					} `json:"team"`
				} `json:"nodes"`
			} `json:"issueLabels"`
		} `json:"data"`
	}
	vars := map[string]string{"id": ticketID, "name": holdTicketLabel}
	if err := l.request(ctx, ticketHoldQuery, vars, &read.Data); err != nil {
		return fmt.Errorf("reading %s's labels: %w", ticketID, err)
	}
	issue := read.Data.Issue
	if issue == nil {
		return fmt.Errorf("reading %s's labels: Linear has no such ticket", ticketID)
	}
	labelIDs := make([]string, 0, len(issue.Labels.Nodes)+1)
	for _, label := range issue.Labels.Nodes {
		if strings.EqualFold(label.Name, holdTicketLabel) {
			return nil
		}
		if label.ID != "" {
			labelIDs = append(labelIDs, label.ID)
		}
	}
	target := ""
	for _, label := range read.Data.IssueLabels.Nodes {
		if !strings.EqualFold(label.Name, holdTicketLabel) || label.ID == "" {
			continue
		}
		if label.Team != nil && label.Team.ID == issue.Team.ID {
			target = label.ID
			break
		}
		if target == "" && (label.Team == nil || label.Team.ID == "") {
			target = label.ID
		}
		if target == "" {
			target = label.ID
		}
	}
	if target == "" {
		return fmt.Errorf("holding %s: Linear has no %s label", ticketID, holdTicketLabel)
	}
	if !slices.Contains(labelIDs, target) {
		labelIDs = append(labelIDs, target)
	}
	var updated struct {
		Data struct {
			IssueUpdate struct {
				Success bool `json:"success"`
				Issue   struct {
					Labels struct {
						Nodes []struct {
							Name string `json:"name"`
						} `json:"nodes"`
					} `json:"labels"`
				} `json:"issue"`
			} `json:"issueUpdate"`
		} `json:"data"`
	}
	updateVars := map[string]any{"id": issue.ID, "labels": labelIDs}
	if err := l.request(ctx, addTicketLabelMutation, updateVars, &updated.Data); err != nil {
		return fmt.Errorf("holding %s: %w", ticketID, err)
	}
	held := slices.ContainsFunc(updated.Data.IssueUpdate.Issue.Labels.Nodes, func(label struct {
		Name string `json:"name"`
	}) bool {
		return strings.EqualFold(label.Name, holdTicketLabel)
	})
	if !updated.Data.IssueUpdate.Success || !held {
		return fmt.Errorf("holding %s: Linear did not report the %s label on it", ticketID, holdTicketLabel)
	}
	return nil
}

// TicketStateTypes returns the Linear state type and delegate of each named
// ticket, keyed by identifier, failing unless every batch was read and the
// token reads as the configured agent. A ticket Linear does not return is
// absent from the result.
func (l Linear) TicketStateTypes(ctx context.Context, tickets []string) (map[string]TicketState, error) {
	states := make(map[string]TicketState, len(tickets))
	for start := 0; start < len(tickets); start += ticketStatesBatch {
		batch := tickets[start:min(start+ticketStatesBatch, len(tickets))]
		if err := l.addTicketStateTypes(ctx, batch, states); err != nil {
			return nil, err
		}
	}
	return states, nil
}

// addTicketStateTypes reads one batch and adds each ticket's state and
// delegate to states, leaving a ticket the reply did not carry out of it. A
// ticket Linear reports as not found is left out the same way, while the rest
// of the batch is still read. Whether the delegate is the configured agent is
// decided here, since the poll has no agent id to compare against.
func (l Linear) addTicketStateTypes(ctx context.Context, tickets []string, states map[string]TicketState) error {
	query, variables := ticketStatesQuery(tickets)
	var resp struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := l.request(ctx, query, variables, &resp.Data); err != nil {
		missing, data, ok := missingTickets(err, len(tickets))
		if !ok {
			return fmt.Errorf("reading the state of %d tickets: %w", len(tickets), err)
		}
		if err := json.Unmarshal(data, &resp.Data); err != nil {
			return fmt.Errorf("reading the state of %d tickets: %w", len(tickets), err)
		}
		// An error under a ticket's own field can leave its state beside a null
		// delegate, which must not read as undelegated.
		for _, alias := range missing {
			delete(resp.Data, alias)
		}
	}
	var viewer struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(resp.Data["viewer"], &viewer); err != nil || viewer.ID == "" {
		return fmt.Errorf("reading the state of %d tickets: the reply carried no viewer", len(tickets))
	}
	if err := l.checkViewer(viewer.ID); err != nil {
		return err
	}
	for i, ticket := range tickets {
		raw := resp.Data[ticketStateAlias(i)]
		if len(raw) == 0 {
			continue
		}
		var node struct {
			State    linearState `json:"state"`
			Delegate *struct {
				ID string `json:"id"`
			} `json:"delegate"`
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			return fmt.Errorf("reading the state of %s: %w", ticket, err)
		}
		if node.State.Type != "" {
			states[ticket] = TicketState{
				StateType: node.State.Type,
				Delegated: node.Delegate != nil && node.Delegate.ID == l.Delegate,
			}
		}
	}
	return nil
}

// StartTicket sets a claimed ticket's state In Progress and reports the state
// it held before, which an undone claim restores the ticket to. Only a ticket
// nobody has begun is moved: one already started — In Review among them, which
// Linear's own pull-request automation sets — finished or canceled is left
// where it is. An empty report says the claim moved nothing, so a requeue or an
// abandon has nothing of its own to undo.
func (l Linear) StartTicket(ctx context.Context, ticketID string) (string, error) {
	ticket, err := l.ticketState(ctx, ticketID)
	if err != nil {
		return "", err
	}
	target, ok := inProgressState(ticket.Team.States.Nodes)
	if !ok || ticket.State.ID == target.ID || !slices.Contains(unstartedStates, ticket.State.Type) {
		return "", nil
	}
	if err := l.setTicketState(ctx, ticket.ID, target.ID, ticket.SortOrder); err != nil {
		return "", err
	}
	return ticket.State.ID, nil
}

// RestoreTicket returns a claimed ticket to stateID, the state it held before
// the claim, writing its manual order back as StartTicket does. A ticket that
// has left the In Progress state its claim set — whether Linear's own
// pull-request automation moved it or the owner did — is left where it is.
func (l Linear) RestoreTicket(ctx context.Context, ticketID, stateID string) error {
	if stateID == "" {
		return nil
	}
	ticket, err := l.ticketState(ctx, ticketID)
	if err != nil {
		return err
	}
	if current, ok := inProgressState(ticket.Team.States.Nodes); !ok || ticket.State.ID != current.ID {
		return nil
	}
	return l.setTicketState(ctx, ticket.ID, stateID, ticket.SortOrder)
}

// TicketMove is one ticket's move to another state: Linear's own ids, the manual
// order written back with it, and when the ticket last changed before the move.
type TicketMove struct {
	IssueID string
	StateID string
	Order   float64
	From    time.Time
}

// ErrMoveUnknown reports a move Linear never answered, or a failed one that could
// not be read back, so it may still land or have landed.
var ErrMoveUnknown = errors.New("whether the ticket's move landed is unknown")

// moveReadTimeout bounds the read that follows a failed move, which outlives the
// poll's own deadline.
const moveReadTimeout = 10 * time.Second

// CompletionMove reads the ticket and returns the move to its team's completed
// state, the one named Done, else the first. It reports false for a ticket that
// is already closed, and fails for a team with no completed state.
func (l Linear) CompletionMove(ctx context.Context, ticketID string) (TicketMove, bool, error) {
	ticket, err := l.ticketState(ctx, ticketID)
	if err != nil {
		return TicketMove{}, false, err
	}
	if !ticketOpen(ticket.State.Type) {
		return TicketMove{}, false, nil
	}
	target := stateOfType(ticket.Team.States.Nodes, stateTypeCompleted, "Done")
	if target == "" {
		return TicketMove{}, false, fmt.Errorf("completing %s: its team has no completed state", ticketID)
	}
	return TicketMove{IssueID: ticket.ID, StateID: target, Order: ticket.SortOrder, From: ticket.UpdatedAt}, true, nil
}

// MoveTicket makes move on the ticket and reports whether Linear holds it in
// move's state. A move that failed is read back, so one Linear made before the
// reply was lost counts as made. One that cannot be read back, or that Linear
// never answered and has not made yet, is ErrMoveUnknown.
// A ticket moved at another order is reported moved, with the error.
func (l Linear) MoveTicket(ctx context.Context, ticketID string, move TicketMove) (bool, error) {
	err := l.setTicketState(ctx, move.IssueID, move.StateID, move.Order)
	if err == nil {
		return true, nil
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveReadTimeout)
	defer cancel()
	ticket, readErr := l.ticketState(readCtx, ticketID)
	switch {
	case readErr != nil:
		return false, fmt.Errorf("%w: %w; %w", ErrMoveUnknown, err, readErr)
	case ticket.State.ID != move.StateID && unanswered(err):
		return false, fmt.Errorf("%w: %w", ErrMoveUnknown, err)
	case ticket.State.ID != move.StateID:
		return false, err
	case ticket.SortOrder != move.Order:
		return true, err
	}
	return true, nil
}

// unanswered reports whether a request ended with no answer from Linear: cut
// short, timed out, or its connection lost.
func unanswered(err error) bool {
	var lost *url.Error
	var network net.Error
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &lost) || errors.As(err, &network) && network.Timeout()
}

// inProgressState is the team's In Progress state: the one named so, since a
// team's own states are the only authority on which id that is.
func inProgressState(states []linearState) (linearState, bool) {
	for _, state := range states {
		if strings.EqualFold(strings.TrimSpace(state.Name), inProgressStateName) {
			return state, true
		}
	}
	return linearState{}, false
}

// ticketState reads the ticket's own id, its state, its manual order and its
// team's workflow states.
func (l Linear) ticketState(ctx context.Context, ticketID string) (linearTicket, error) {
	var resp struct {
		Data struct {
			Issue *linearTicket `json:"issue"`
		} `json:"data"`
	}
	if err := l.request(ctx, ticketStateQuery, map[string]string{"id": ticketID}, &resp.Data); err != nil {
		return linearTicket{}, fmt.Errorf("reading the state of %s: %w", ticketID, err)
	}
	if resp.Data.Issue == nil {
		return linearTicket{}, fmt.Errorf("reading the state of %s: Linear has no such ticket", ticketID)
	}
	return *resp.Data.Issue, nil
}

// setTicketState moves the ticket to stateID, writing order back with it, and
// fails unless Linear reports the ticket in that state, at that order.
func (l Linear) setTicketState(ctx context.Context, issueID, stateID string, order float64) error {
	var resp struct {
		Data struct {
			IssueUpdate struct {
				Success bool `json:"success"`
				Issue   struct {
					State     linearState `json:"state"`
					SortOrder float64     `json:"sortOrder"`
				} `json:"issue"`
			} `json:"issueUpdate"`
		} `json:"data"`
	}
	variables := struct {
		ID    string  `json:"id"`
		State string  `json:"state"`
		Order float64 `json:"order"`
	}{ID: issueID, State: stateID, Order: order}
	if err := l.request(ctx, setTicketStateMutation, variables, &resp.Data); err != nil {
		return fmt.Errorf("moving %s to state %s: %w", issueID, stateID, err)
	}
	update := resp.Data.IssueUpdate
	if !update.Success || update.Issue.State.ID != stateID || update.Issue.SortOrder != order {
		return fmt.Errorf("moving %s to state %s: Linear reported %s at order %v, want %s at %v",
			issueID, stateID, update.Issue.State.ID, update.Issue.SortOrder, stateID, order)
	}
	return nil
}

// issue is the issue one reply's node names.
func (n linearIssue) issue() Issue {
	issue := Issue{
		ID:        n.Identifier,
		UUID:      n.ID,
		URL:       n.URL,
		Title:     n.Title,
		Body:      n.Description,
		Priority:  n.Priority,
		StateType: n.State.Type,
		CreatedAt: n.CreatedAt,
		UpdatedAt: n.UpdatedAt,
	}
	if n.Delegate != nil {
		issue.DelegatedTo = n.Delegate.ID
	}
	if n.Project != nil {
		issue.Project = n.Project.Name
	}
	if m := n.Milestone; m != nil {
		issue.Milestone = Milestone{ID: m.ID, Name: m.Name, SortOrder: m.SortOrder}
	}
	for _, label := range n.Labels.Nodes {
		issue.Labels = append(issue.Labels, label.Name)
	}
	for _, rel := range n.Relations.Nodes {
		if rel.Type == blocksRelation {
			issue.Blocks = append(issue.Blocks, rel.RelatedIssue.Identifier)
		}
	}
	for _, rel := range n.InverseRelations.Nodes {
		if rel.Type == blocksRelation {
			issue.BlockedBy = append(issue.BlockedBy, rel.Issue.Identifier)
			if blockerOpen(rel.Issue.State.Type) {
				issue.BlockedByOpen = append(issue.BlockedByOpen, rel.Issue.Identifier)
				if issue.BlockerStates == nil {
					issue.BlockerStates = map[string]string{}
				}
				issue.BlockerStates[rel.Issue.Identifier] = rel.Issue.State.Type
				if rel.Issue.Title != "" {
					if issue.BlockerTitles == nil {
						issue.BlockerTitles = map[string]string{}
					}
					issue.BlockerTitles[rel.Issue.Identifier] = rel.Issue.Title
				}
			}
		}
	}
	return issue
}

// blockerOpen reports whether a blocked-by issue Linear relates to a ticket
// still holds it: every state type but the two that mean finished, and a state
// the reply did not carry, which counts as open.
func blockerOpen(stateType string) bool {
	return stateType != stateTypeCompleted && stateType != stateTypeCanceled
}

// ticketOpen reports whether a ticket of stateType is known to be open: a state
// the reply did not carry is not.
func ticketOpen(stateType string) bool {
	return stateType != "" && blockerOpen(stateType) && stateType != stateTypeDuplicate
}

// checkViewer fails unless the viewer a reply carried is the configured
// delegate, which is what proves the token reads as that agent.
func (l Linear) checkViewer(id string) error {
	if id == l.Delegate {
		return nil
	}
	return fmt.Errorf("%w: the Linear token reads as %s, not the configured delegate %s",
		ErrDelegateMismatch, id, l.Delegate)
}

// request posts one operation with the poll's token, minting a successor when
// Linear refuses it.
func (l Linear) request(ctx context.Context, query string, variables, out any) error {
	return linear.DoRefreshing(ctx, l.Tokens, func(token string) error {
		api := linear.Client{Endpoint: l.Endpoint, Token: token, HTTP: l.Client, MaxReply: maxLinearResponseBytes}
		return api.Do(ctx, query, variables, out)
	})
}

// pageSize is the page the client asks for: the configured one when it is
// positive, else the default.
func (l Linear) pageSize() int {
	if l.Page > 0 {
		return l.Page
	}
	return linearPage
}

// listIssues walks every page of query, whose variables beyond the paging are
// vars. The cursor is omitted rather than sent empty on the first page, since ""
// is not a cursor Linear can resume from.
func (l Linear) listIssues(ctx context.Context, query string, vars map[string]any) ([]Issue, error) {
	var (
		issues []Issue
		cursor string
	)
	for {
		variables := maps.Clone(vars)
		variables["first"] = l.pageSize()
		if cursor != "" {
			variables["after"] = cursor
		}
		var resp linearResponse
		if err := l.request(ctx, query, variables, &resp.Data); err != nil {
			return nil, err
		}
		if err := l.checkViewer(resp.Data.Viewer.ID); err != nil {
			return nil, err
		}
		for _, node := range resp.Data.Issues.Nodes {
			issues = append(issues, node.issue())
		}
		if !resp.Data.Issues.PageInfo.HasNextPage {
			return issues, nil
		}
		cursor = resp.Data.Issues.PageInfo.EndCursor
	}
}

// stateTypeDuplicate is the state type a team's Duplicate state carries: a
// closed ticket, like completed and canceled ones.
const stateTypeDuplicate = "duplicate"

// stateTypeTriage is the state type of a ticket still to be accepted into the team.
const stateTypeTriage = "triage"

// openArchivedQuery reads the archived tickets of the named projects that sit in
// a milestone and are not closed, each with its team's workflow states, so the
// canceled-type state is resolved per team.
const openArchivedQuery = `query OpenArchived($projects: [String!], $first: Int, $after: String) {
  viewer {
    id
  }
  issues(
    includeArchived: true
    filter: {
      project: { name: { in: $projects } }
      projectMilestone: { null: false }
      archivedAt: { null: false }
      state: { type: { nin: [` + doneStateTypes + `, "` + stateTypeDuplicate + `"] } }
    }
    first: $first
    after: $after
  ) {
    nodes {
      id
      identifier
      archivedAt
      state {
        type
      }
      project {
        name
      }
      team {
        states {
          nodes {
            id
            name
            type
          }
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`

// cancelArchivedMutation cancels a ticket and takes it out of its milestone,
// reading both back.
const cancelArchivedMutation = `mutation CancelArchived($id: String!, $state: String!) {
  issueUpdate(id: $id, input: { stateId: $state, projectMilestoneId: null }) {
    success
    issue {
      state {
        id
      }
      projectMilestone {
        id
      }
    }
  }
}`

// OpenArchived returns the archived tickets of the named projects that still
// sit open in a milestone, failing unless every page was read and the token
// reads as the configured agent. A ticket whose team has no canceled-type state
// carries an empty CanceledState.
func (l Linear) OpenArchived(ctx context.Context, projects []string) ([]ArchivedTicket, error) {
	var (
		out    []ArchivedTicket
		cursor string
	)
	for {
		variables := map[string]any{"projects": projects, "first": l.pageSize()}
		if cursor != "" {
			variables["after"] = cursor
		}
		var resp struct {
			Viewer struct {
				ID string `json:"id"`
			} `json:"viewer"`
			Issues struct {
				Nodes []struct {
					ID         string      `json:"id"`
					Identifier string      `json:"identifier"`
					ArchivedAt string      `json:"archivedAt"`
					State      linearState `json:"state"`
					Project    *struct {
						Name string `json:"name"`
					} `json:"project"`
					Team struct {
						States struct {
							Nodes []linearState `json:"nodes"`
						} `json:"states"`
					} `json:"team"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"issues"`
		}
		if err := l.request(ctx, openArchivedQuery, variables, &resp); err != nil {
			return nil, err
		}
		if err := l.checkViewer(resp.Viewer.ID); err != nil {
			return nil, err
		}
		for _, n := range resp.Issues.Nodes {
			if n.ArchivedAt == "" || n.State.Type == stateTypeCompleted || n.State.Type == stateTypeCanceled ||
				n.State.Type == stateTypeDuplicate {
				continue
			}
			t := ArchivedTicket{IssueID: n.ID, ID: n.Identifier}
			if n.Project != nil {
				t.Project = n.Project.Name
			}
			t.CanceledState = stateOfType(n.Team.States.Nodes, stateTypeCanceled, "Canceled")
			out = append(out, t)
		}
		if !resp.Issues.PageInfo.HasNextPage {
			return out, nil
		}
		if resp.Issues.PageInfo.EndCursor == "" {
			return nil, errors.New("reading archived tickets: Linear reported another page without a cursor")
		}
		cursor = resp.Issues.PageInfo.EndCursor
	}
}

// stateOfType is the id of the team's state of type kind named name, else of its
// first state of that type, else empty.
func stateOfType(states []linearState, kind, name string) string {
	id := ""
	for _, s := range states {
		if s.Type != kind {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(s.Name), name) {
			return s.ID
		}
		if id == "" {
			id = s.ID
		}
	}
	return id
}

// CancelArchived sets t to its team's canceled-type state and takes it out of
// its milestone, failing unless Linear reads it back in that state with no
// milestone.
func (l Linear) CancelArchived(ctx context.Context, t ArchivedTicket) error {
	if t.CanceledState == "" {
		return fmt.Errorf("cancelling %s: its team has no canceled state", t.ID)
	}
	var resp struct {
		IssueUpdate struct {
			Success bool `json:"success"`
			Issue   struct {
				State     linearState `json:"state"`
				Milestone *struct {
					ID string `json:"id"`
				} `json:"projectMilestone"`
			} `json:"issue"`
		} `json:"issueUpdate"`
	}
	variables := map[string]string{"id": t.IssueID, "state": t.CanceledState}
	if err := l.request(ctx, cancelArchivedMutation, variables, &resp); err != nil {
		return fmt.Errorf("cancelling %s: %w", t.ID, err)
	}
	u := resp.IssueUpdate
	if !u.Success || u.Issue.State.ID != t.CanceledState || u.Issue.Milestone != nil {
		return fmt.Errorf("cancelling %s: Linear did not read it back canceled outside its milestone", t.ID)
	}
	return nil
}
