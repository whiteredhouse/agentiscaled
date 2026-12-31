package node

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/google/agentmesh/api"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// networkServerName is the name under which a hosted run gets the network's
// agents as an MCP server.
const networkServerName = "agentiscale-network"

// networkTokenEnv carries a run's token to a runtime that reads its MCP
// credential from the environment (Codex).
const networkTokenEnv = caller.NetworkTokenEnv

// networkTicketEnv is where an ACP agent's network bridge finds its
// one-time ticket (RunNetworkBridge).
const networkTicketEnv = "AGENTISCALE_NETWORK_TICKET"

// networkScope is all a run's token allows: A2A calls to agents.
const networkScope = "a2a://*"

// networkAccess is a hosted run's way to the network's other agents: an MCP
// server on loopback and the bearer token it takes.
type networkAccess struct {
	URL   string
	Token string
	// ticket, when set, mints a one-time ticket that the network bridge
	// (agentiscaled network-bridge) exchanges for a bearer of its own that
	// reaches the same grant as Token, for a runtime that can start an MCP
	// server but has no place to keep a credential that the agent cannot
	// read (agy). revoke drops the ticket and that bearer; until then the
	// bearer lasts as long as the grant.
	ticket func() (ticket string, revoke func(), err error)
	// turnBearer, when set, mints a bearer of its own that reaches the same
	// grant as Token, for a run that hands its bearer to a process of the
	// turn (Codex, Claude Code, grok and the commands they start): revoke
	// drops it when the turn ends, so a later turn of the task opens the
	// grant to a bearer this turn never saw.
	turnBearer func() (bearer string, revoke func(), err error)
}

// runBearer is the bearer of one run of the turn, which the run's
// processes get in place of Token: revoke, when the run has ended, drops
// it, so that what saw it in this turn cannot reach the network in a later
// turn of the task.
func (n *networkAccess) runBearer() (bearer string, revoke func(), err error) {
	if n.turnBearer == nil {
		return "", nil, errors.New("the turn's network has no bearer for a run")
	}
	bearer, revoke, err = n.turnBearer()
	if err != nil {
		return "", nil, fmt.Errorf("the turn's network: %w", err)
	}
	return bearer, revoke, nil
}

// networkTicketTTL bounds how long a ticket waits for the bridge.
const networkTicketTTL = 2 * time.Minute

// networkTicket is a one-time secret for a bearer of its own (alias) that
// reaches grant.
type networkTicket struct {
	alias   string
	grant   *networkGrant
	expires time.Time
}

const networkInstructions = `agentiscale-network: the other agents of the network this agent serves in. You are already the agent a task was given to: call another agent only for what your own directory, tools and model cannot do, such as files or tools on another machine or a review by a different model, and do the rest yourself. Use list_agents to find them, get_agent_card to read what one does, send_task to give it a task, get_task (with wait_seconds) to follow the task until it ends (completed, rejected, cancelled, timeout or failed), and cancel_task to stop it. Give the service and peer_id of the agent's row in list_agents in every call about a task. A task in state input_required waits for your answer to the agent's question (its message): answer with send_task, giving the task's task_id. These tools work only while your own task runs, and an agent you call cannot call further agents.`

// taskNetwork gives each turn of a hosted agent's task its own way to the
// network: the node mints a sealed token that allows only A2A calls and
// expires with the turn, and this MCP server on loopback takes it as a bearer
// credential. Every call it makes for the run carries the token to the node,
// which checks it (signature, expiry, revocation, the A2A-only rule) before
// the call leaves for another node or reaches a local agent, and sends it on
// in place of the node's own credential. When the turn ends the token is
// revoked at the node and forgotten here. The run never gets the node's
// socket or credential.
type taskNetwork struct {
	// socket is the node API's Unix socket, agentSocket the local agent
	// API's.
	socket, agentSocket string
	url                 string
	// discover lists the A2A agents of other nodes.
	discover func(context.Context) ([]*api.DiscoveredProvider, error)
	node     *http.Client

	// runs are the turns of the agents served with this network, from
	// their admission until their task let go of what it holds over its
	// turns (endTask), also those of an agent a reload took away.
	runs workCount
	// calls are the tool calls being served, of every grant.
	calls workCount
	// cancelling are the cancels of tasks that ended tasks sent
	// (cancelSent).
	cancelling workCount
	// life ends when the node stops, as does the renewal of its agents'
	// credentials (agentIdentity.run).
	life context.Context
	// renewing are the turns' token renewals (renewTurn).
	renewing workCount
	// admitted, if set, learns of each request ServeHTTP lets through to
	// a grant; tests use it.
	admitted func()
	// identity, if set, holds the agents' own credentials, from which
	// their turns' tokens are made instead of from the node's.
	identity *agentIdentity

	mu sync.Mutex
	// grants are the tasks' grants by the hash of their bearers, and
	// byTask the same grants by their tasks.
	grants map[[sha256.Size]byte]*networkGrant
	byTask map[a2a.TaskID]*networkGrant
	// tickets are the one-time tickets not yet redeemed, by their hashes.
	tickets map[[sha256.Size]byte]networkTicket
	// sent holds, for each running task of a hosted agent, the tasks it has
	// sent, across the turns of the task and so across their tokens. The
	// node is the sender of all of them, as of its owner's own tasks and
	// those of its other agents, so the agent may follow, answer or cancel
	// only these.
	sent map[a2a.TaskID]*sentTasks
}

// networkGrant is the network of one task of a hosted agent over all its
// turns: one MCP server, which the run reaches with the grant's bearer, a
// secret of this server's that is no credential anywhere else. A turn opens
// it with the turn's token (begin) until the turn ends; between turns the
// server refuses requests and has no token to call with, and calls in
// flight end with the turn. So a run whose process outlives its turn, such
// as an ACP agent waiting for an answer, keeps its MCP session, and its
// next turn's calls carry that turn's token.
type networkGrant struct {
	bearer  string
	handler http.Handler
	server  *mcp.Server

	mu   sync.Mutex
	turn *grantTurn // nil between turns
	// opening holds requests that can create an MCP session. It becomes nil
	// when the grant closes, so an already admitted HTTP request cannot reopen it.
	opening map[*http.ResponseController]struct{}
}

// grantTurn is the turn that holds a grant open.
type grantTurn struct {
	expires time.Time
	life    context.Context
	end     context.CancelFunc

	mu sync.Mutex
	// token is what the turn's calls present now: a token made from an
	// agent's own credential ends with that credential, often before the
	// turn, and is renewed (taskNetwork.renewTurn).
	token turnToken
}

// turnToken is a token a turn's calls present, until expires.
type turnToken struct {
	token   string
	expires time.Time
}

// currentToken is the token the turn's calls present now.
func (t *grantTurn) currentToken() (string, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.token.token, t.token.expires
}

func (t *grantTurn) held() turnToken {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.token
}

func (t *grantTurn) swap(token turnToken) {
	t.mu.Lock()
	t.token = token
	t.mu.Unlock()
}

// current is the turn holding g open, nil when it ended or its token expired.
func (g *networkGrant) current() *grantTurn {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.turn != nil && (g.turn.life.Err() != nil || !time.Now().Before(g.turn.expires)) {
		g.turn.end()
		g.turn = nil
	}
	return g.turn
}

// begin opens g until ctx ends, the token expires, or the run releases it.
func (g *networkGrant) begin(ctx context.Context, token string, expires time.Time) (end func()) {
	end, _ = g.beginTurn(ctx, turnToken{token: token, expires: expires}, expires)
	return end
}

// beginTurn opens g until ctx ends, expires comes, or the run releases it,
// with token for its calls.
func (g *networkGrant) beginTurn(ctx context.Context, token turnToken, expires time.Time) (end func(), turn *grantTurn) {
	life, cancel := context.WithDeadline(ctx, expires)
	t := &grantTurn{token: token, expires: expires, life: life, end: cancel}
	g.mu.Lock()
	if g.turn != nil {
		g.turn.end()
	}
	g.turn = t
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		// Ending does not wait for calls in flight: it cancels them.
		cancel()
		if g.turn == t {
			g.turn = nil
		}
	}, t
}

// close ends g for good: its turn and its MCP sessions.
func (g *networkGrant) close() {
	g.mu.Lock()
	if g.turn != nil {
		g.turn.end()
		g.turn = nil
	}
	for request := range g.opening {
		// Interrupt a handshake still reading its body or writing its response.
		_ = request.SetReadDeadline(time.Now())
		_ = request.SetWriteDeadline(time.Now())
	}
	g.opening = nil
	g.mu.Unlock()
	go g.closeSessions()
}

func (g *networkGrant) closeSessions() {
	for session := range g.server.Sessions() {
		_ = session.Close()
	}
}

func (g *networkGrant) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Only a POST without a session ID can open a persistent session.
	if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") == "" {
		request := http.NewResponseController(w)
		g.mu.Lock()
		if g.opening == nil {
			g.mu.Unlock()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		g.opening[request] = struct{}{}
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			delete(g.opening, request)
			closed := g.opening == nil
			g.mu.Unlock()
			if closed {
				// The SDK may have registered this session after close took its snapshot.
				go g.closeSessions()
			}
		}()
	}
	g.handler.ServeHTTP(w, r)
}

// sentTasks are the tasks one task of a hosted agent has sent. Each send is
// recorded, with the message ID the node gives it, before it goes out: the
// agent it went to knows its task by that ID too (deliveries), so a send
// whose answer never came back can still be found, and cancelled, when the
// task that sent it ends (cancelSent).
type sentTasks struct {
	mu sync.Mutex
	// sends are the sends that went out or are on their way, by message
	// ID, and tasks those whose answers named their tasks.
	sends map[string]*sentTask
	tasks map[sentTaskKey]bool
	// claim names the sender these tasks went out as (taskClaim): the
	// agents they went to show them to it alone, so only it can cancel
	// them.
	claim string
	// agent is the ID of the agent whose task sends these, whose own
	// credential, when the node holds one, makes the cancels' token.
	agent string
	// ended, once the task that sent these has ended, cancels a task whose
	// send's answer comes after that; no new send is let out.
	ended func(claim string, t sentTask)
}

// sentTask is one send: the agent it went to, the message ID it went out
// with and, once its answer came, the ID that agent gave its task.
type sentTask struct {
	target    caller.Target
	messageID string
	id        string
}

// sentTaskKey names a task by the agent it went to and the ID that agent
// gave it: each agent makes its own IDs, so two may give the same one.
type sentTaskKey struct {
	target caller.Target
	id     string
}

func newSentTasks() *sentTasks {
	return &sentTasks{sends: map[string]*sentTask{}, tasks: map[sentTaskKey]bool{}}
}

// maxSentTasks bounds the tasks one task of a hosted agent may send.
const maxSentTasks = 64

// Reserve records a send to target, under the message ID it gives the send
// to go out with, before it goes out, so that no send goes out past the
// bound, however many run at once, nor unrecorded. sent records the task
// the send's answer names; unsent drops a send that never went out. A send
// that went out but whose answer never came calls neither: it stays
// recorded by its message ID alone.
func (s *sentTasks) Reserve(target caller.Target) (messageID string, sent func(id string), unsent func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended != nil {
		return "", nil, nil, errors.New("refused: your task has ended")
	}
	if len(s.sends) >= maxSentTasks {
		return "", nil, nil, fmt.Errorf("refused: your task may send at most %d tasks", maxSentTasks)
	}
	messageID = uuid.NewString()
	send := &sentTask{target: target, messageID: messageID}
	s.sends[messageID] = send
	var once sync.Once
	return messageID, func(id string) {
			once.Do(func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				send.id = id
				s.tasks[sentTaskKey{target, id}] = true
				if s.ended != nil {
					s.ended(s.claim, *send)
				}
			})
		}, func() {
			once.Do(func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				delete(s.sends, messageID)
			})
		}, nil
}

// named records the sender these tasks go out as, and the ID of the agent
// whose task sends them.
func (s *sentTasks) named(claim, agentID string) {
	s.mu.Lock()
	s.claim, s.agent = claim, agentID
	s.mu.Unlock()
}

// agentID is the ID of the agent whose task sends these.
func (s *sentTasks) agentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

// end marks the task that sent these as ended, and gives its sends and the
// sender they went out as, to cancel. A send whose answer comes later goes
// to cancel then.
func (s *sentTasks) end(cancel func(claim string, t sentTask)) (sends []sentTask, claim string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended != nil {
		return nil, s.claim
	}
	s.ended = cancel
	for _, send := range s.sends {
		sends = append(sends, *send)
	}
	return sends, s.claim
}

// Check says whether the task is one these were sent as, to target.
func (s *sentTasks) Check(id string, target caller.Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.tasks[sentTaskKey{target, id}] {
		return fmt.Errorf("task %s is not one you sent to %s; use the task_id, service and peer_id of a task your send_task created", id, target.Service)
	}
	return nil
}

// serveTaskNetwork serves the network's agents to hosted runs on a loopback
// port until ctx ends.
func serveTaskNetwork(ctx context.Context, socket, agentSocket string, discover func(context.Context) ([]*api.DiscoveredProvider, error)) (*taskNetwork, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	n := &taskNetwork{
		life:   ctx,
		socket: socket, agentSocket: agentSocket, discover: discover,
		url:     "http://" + ln.Addr().String() + "/mcp",
		node:    nodeclient.SocketClient(socket),
		grants:  map[[sha256.Size]byte]*networkGrant{},
		byTask:  map[a2a.TaskID]*networkGrant{},
		sent:    map[a2a.TaskID]*sentTasks{},
		tickets: map[[sha256.Size]byte]networkTicket{},
	}
	n.node.Timeout = 10 * time.Second
	srv := &http.Server{Handler: n, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("agent network API: %v", err)
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	return n, nil
}

// ServeHTTP admits a request only with the bearer of a task that has not
// ended; only a turn that runs can call a tool.
func (n *taskNetwork) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == networkTicketPath {
		n.redeem(w, r)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" || r.URL.Path != "/mcp" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	key := sha256.Sum256([]byte(bearer))
	n.mu.Lock()
	g := n.grants[key]
	n.mu.Unlock()
	// Between turns the bearer still reaches its server, so that the run
	// keeps its MCP session, but no tool call runs (newGrant).
	if g == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if n.admitted != nil {
		n.admitted()
	}
	g.serveHTTP(w, r)
}

// grant mints a token for a turn of agent's task that may run for at most
// ttl, whose calls go out at delegation depth depth, and opens the network to
// it. The token is made from the agent's own credential, which id names,
// when the node holds one (agentIdentity), and from the node's otherwise.
// release revokes the token; call it when the turn ends, and forget when
// the task ends.
//
// The task's endpoint (access) comes also when the turn gets no token
// (err), so that a run whose process lasts into a later turn, which may get
// one, knows it: its tool calls then fail until then. access is nil only
// when the endpoint itself cannot be made.
func (n *taskNetwork) grant(ctx context.Context, agent caller.AgentName, id string, task a2a.TaskID, ttl time.Duration, depth int) (access *networkAccess, release func(), err error) {
	g, err := n.grantFor(agent, task)
	if err != nil {
		return nil, nil, err
	}
	access = n.access(g)
	if ttl <= 0 {
		return access, func() {}, errors.New("no running time left")
	}
	claim, err := taskClaim(depth, task)
	if err != nil {
		return access, func() {}, err
	}
	n.sentBy(task).named(claim, id)
	expires := time.Now().Add(ttl)
	token, err := n.mintFor(ctx, id, claim, expires, time.Now().Add(agentCredentialMinLife))
	switch {
	case errors.Is(err, errNoAgentCredential):
		// The turn opens without a token: its calls wait until the
		// agent's credential comes (renewTurn), never going out with the
		// node's.
		log.Printf("agent %s: this turn of task %s calls other agents once its own credential is ready", agent, task)
		token = turnToken{}
	case err != nil:
		return access, func() {}, fmt.Errorf("mint the task's network token: %w", err)
	}
	endTurn, turn := g.beginTurn(ctx, token, expires)
	minted := &mintedTokens{}
	if token.token != "" {
		minted.tokens = []string{token.token}
	}
	if token.expires.Before(expires) {
		n.renewing.Go(func() { n.renewTurn(turn, id, claim, minted) })
	}
	release = func() {
		endTurn()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, token := range minted.end() {
			if err := n.revoke(ctx, token); err != nil {
				// It still expires with the turn's deadline.
				log.Printf("agent %s: revoke the task's network token: %v", agent, err)
			}
		}
	}
	return access, release, nil
}

// stopping is closed when the node stops.
func (n *taskNetwork) stopping() <-chan struct{} {
	if n.life == nil {
		return nil
	}
	return n.life.Done()
}

// mintedTokens are the tokens made for one turn, all revoked when it ends.
type mintedTokens struct {
	mu     sync.Mutex
	tokens []string
	ended  bool
}

// add records token, unless the turn has ended: then the caller revokes it.
func (m *mintedTokens) add(token string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended {
		return false
	}
	m.tokens = append(m.tokens, token)
	return true
}

func (m *mintedTokens) end() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = true
	return m.tokens
}

// turnTokenRenew is how long before its token ends a turn gets a new one.
var turnTokenRenew = 2 * time.Minute

// renewTurn gives turn, whose token ends before the turn does (or which has
// none yet), a new token before each ends, until the turn ends: from the
// agent's renewed credential, or, on a network whose agents call with the
// node's credential, from the node's. Without either, the turn's calls
// wait. A token in use is not revoked when its successor comes: calls in
// flight keep it until it ends or the turn does.
func (n *taskNetwork) renewTurn(turn *grantTurn, id, claim string, minted *mintedTokens) {
	waiting := false
	for {
		held := turn.held()
		if !held.expires.Before(turn.expires) {
			return
		}
		select {
		case <-turn.life.Done():
			return
		case <-time.After(time.Until(held.expires.Add(-turnTokenRenew))):
		}
		after := held.expires
		if least := time.Now().Add(agentCredentialMinLife); after.Before(least) {
			after = least
		}
		token, err := n.mintFor(turn.life, id, claim, turn.expires, after)
		if err != nil {
			if turn.life.Err() != nil {
				return
			}
			if !waiting {
				log.Printf("renew the network token of task %s: %v", claim, err)
			}
			waiting = true
			select {
			case <-turn.life.Done():
				return
			case <-time.After(agentIdentityEvery):
			}
			continue
		}
		if !minted.add(token.token) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = n.revoke(ctx, token.token)
			cancel()
			return
		}
		waiting = false
		turn.swap(token)
	}
}

// mintFor mints a token for claim until expires. On a node without agent
// identity, or a network whose agents call with the node's credential for
// this run, it is made from the node's credential. Otherwise it is made
// only from the agent's own credential, one that lasts past after, and
// without one mintFor fails with errNoAgentCredential (errNoAgentID for an
// agent without an ID), also before the network has answered. The token
// ends with the credential it is made from, if that ends first.
func (n *taskNetwork) mintFor(ctx context.Context, id, claim string, expires, after time.Time) (turnToken, error) {
	if n.identity.usesNode() {
		token, err := n.mint(ctx, claim, expires)
		return turnToken{token: token, expires: expires}, err
	}
	if id == "" {
		return turnToken{}, errNoAgentID
	}
	cred, own := n.identity.credential(id, after)
	if !own {
		return turnToken{}, errNoAgentCredential
	}
	ends := expires
	if cred.expires.Before(ends) {
		ends = cred.expires
	}
	token, err := n.mintFrom(ctx, claim, ends, cred.token)
	return turnToken{token: token, expires: ends}, err
}

// grantFor is task's grant, made on its first turn.
func (n *taskNetwork) grantFor(agent caller.AgentName, task a2a.TaskID) (*networkGrant, error) {
	n.mu.Lock()
	g := n.byTask[task]
	n.mu.Unlock()
	if g != nil {
		return g, nil
	}
	g, err := n.newGrant(agent, n.sentBy(task))
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.byTask == nil {
		n.byTask = map[a2a.TaskID]*networkGrant{}
	}
	if other := n.byTask[task]; other != nil {
		delete(n.grants, sha256.Sum256([]byte(g.bearer)))
		return other, nil
	}
	n.byTask[task] = g
	return g, nil
}

// sentBy is the record of the tasks task has sent.
func (n *taskNetwork) sentBy(task a2a.TaskID) *sentTasks {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := n.sent[task]
	if s == nil {
		s = newSentTasks()
		n.sent[task] = s
	}
	return s
}

// forget closes task's network once the task has ended, however it ended,
// and cancels the tasks it sent (cancelSent).
func (n *taskNetwork) forget(task a2a.TaskID) {
	if n == nil {
		return
	}
	n.mu.Lock()
	sent := n.sent[task]
	delete(n.sent, task)
	g := n.byTask[task]
	delete(n.byTask, task)
	if g != nil {
		delete(n.grants, sha256.Sum256([]byte(g.bearer)))
		n.dropTickets(g)
	}
	n.mu.Unlock()
	if g != nil {
		g.close()
	}
	if sent != nil {
		n.cancelSent(sent)
	}
}

// sentCancelTimeout bounds the cancel of the tasks an ended task sent.
const sentCancelTimeout = 30 * time.Second

// sentCancelRetry is how long an ended task's sent tasks wait to be
// cancelled for its agent to have a credential again.
var sentCancelRetry = 10 * time.Minute

// cancelSent cancels the tasks that an ended task sent, and each one whose
// send's answer comes later. Nothing can follow, answer or take the result
// of such a task now: only the task that sent it could, as its sender. So
// it would keep its agent at work for no one, such as one sent with task
// send -no-wait by a turn that was then cancelled. Each cancel goes to the
// agent as that sender, the only one the agent lets cancel the task, with a
// token the node mints for the cancels alone. A task that has already
// ended is left as it is.
//
// A send whose answer never came, such as one on its way when its turn
// ended, is found by its message ID (fenceSend): the agent names the task
// it made of it, or, if the message has not reached it, refuses it from
// then on.
func (n *taskNetwork) cancelSent(sent *sentTasks) {
	id := sent.agentID()
	cancel := func(claim string, sends ...sentTask) {
		n.cancelling.Go(func() { n.cancelTasks(claim, id, sends) })
	}
	if sends, claim := sent.end(func(claim string, t sentTask) { cancel(claim, t) }); len(sends) > 0 {
		cancel(claim, sends...)
	}
}

func (n *taskNetwork) cancelTasks(claim, id string, sends []sentTask) {
	if claim == "" {
		// No turn of the task got a token, so it sent nothing.
		return
	}
	// An agent without a credential right now, such as while a renewal
	// fails, cancels once it has one again, within sentCancelRetry.
	var (
		ctx    context.Context
		cancel context.CancelFunc
		minted turnToken
		err    error
	)
	giveUp := time.Now().Add(sentCancelRetry)
	for waited := false; ; waited = true {
		ctx, cancel = context.WithTimeout(context.Background(), sentCancelTimeout)
		// The credential need only last as long as the cancels may take.
		deadline, _ := ctx.Deadline()
		minted, err = n.mintFor(ctx, id, claim, deadline, deadline)
		if !errors.Is(err, errNoAgentCredential) || !time.Now().Add(agentIdentityEvery).Before(giveUp) {
			break
		}
		cancel()
		if !waited {
			log.Printf("the %d tasks that ended task %s sent are cancelled once its agent has a credential again", len(sends), claim)
		}
		select {
		case <-n.stopping():
			// The node stops, and with it the renewal of credentials:
			// none will come.
			log.Printf("the %d tasks that ended task %s sent are not cancelled: the node stops before its agent has a credential again", len(sends), claim)
			return
		case <-time.After(agentIdentityEvery):
		}
	}
	defer cancel()
	token := minted.token
	if err != nil {
		log.Printf("cancel the %d tasks that ended task %s sent: %v", len(sends), claim, err)
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := n.revoke(ctx, token); err != nil {
			// It expires with sentCancelTimeout.
			log.Printf("revoke the token that cancelled the tasks %s sent: %v", claim, err)
		}
	}()
	c := &caller.Client{
		Mesh:    meshTokenClient(ctx, n.socket, token),
		BaseURL: "http://agentiscaled",
		Local:   meshTokenClient(ctx, n.agentSocket, token),
	}
	var wg sync.WaitGroup
	for _, t := range sends {
		wg.Go(func() {
			if err := cancelSentTask(ctx, c, t); err != nil {
				log.Printf("cancel the task that ended task %s sent to %s as message %s: %v", claim, t.target.Service, t.messageID, err)
			}
		})
	}
	wg.Wait()
}

// cancelSentTask cancels the task t made unless it has already ended,
// finding it by its message ID if t's answer never came.
func cancelSentTask(ctx context.Context, c *caller.Client, t sentTask) error {
	tasks, err := c.TaskClient(ctx, t.target)
	if err != nil {
		return err
	}
	if t.id == "" {
		if t.id, err = fenceSend(ctx, tasks, t.messageID); err != nil || t.id == "" {
			return err
		}
	}
	_, err = tasks.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(t.id)})
	if errors.Is(err, a2a.ErrTaskNotCancelable) {
		return nil
	}
	return err
}

// fenceSend asks the agent which task it made of the message with
// messageID, sent before as the same sender: the agent names it
// (metaDuplicateOf), or, if the message never reached it, says so and
// refuses it from then on (metaFence), so that it never starts. It returns
// "" for a message that made no task. An agent on a node too old to know
// metaFence refuses the request, which has no text, and so cannot say: if
// the message reached it, its task runs on until it ends.
func fenceSend(ctx context.Context, tasks *a2aclient.Client, messageID string) (string, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(""))
	msg.ID = messageID
	msg.Metadata = map[string]any{metaFence: true}
	res, err := tasks.SendMessage(ctx, &a2a.SendMessageRequest{Message: msg})
	if err != nil {
		return "", err
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		return "", fmt.Errorf("the agent answered with %T, not a task", res)
	}
	first, _ := task.Metadata[metaDuplicateOf].(string)
	if first == "" && task.Metadata[metaFence] != true {
		return "", fmt.Errorf("the agent did not say whether message %s reached it, as a node older than this one does, so a task it made of it runs on until it ends: %s", messageID, caller.DescribeTask(task).Message)
	}
	return first, nil
}

// settle waits, until ctx ends, for the turns still running, the tool calls
// still served and the cancels of the tasks that ended tasks sent, in that
// order: a turn's task queues cancels as it ends, and a send that a tool
// call makes may queue one when its answer comes. Call it once no agent
// takes a task any more.
func (n *taskNetwork) settle(ctx context.Context) {
	n.runs.wait(ctx)
	n.calls.wait(ctx)
	n.cancelling.wait(ctx)
}

// agentsStopWait bounds how long a stopping node waits for its agents'
// tasks to end and for the cancels of the tasks they sent.
const agentsStopWait = time.Minute

// workCount counts work under way. Unlike a sync.WaitGroup, it may count
// more while something waits for it.
type workCount struct {
	mu sync.Mutex
	n  int
	// idle is closed when n drops to 0.
	idle chan struct{}
}

func (p *workCount) add() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == 0 {
		p.idle = make(chan struct{})
	}
	p.n++
}

func (p *workCount) done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n--; p.n == 0 {
		close(p.idle)
	}
}

// Go runs f, counted until it returns.
func (p *workCount) Go(f func()) {
	p.add()
	go func() {
		defer p.done()
		f()
	}()
}

// wait waits, until ctx ends, for the count to drop to 0.
func (p *workCount) wait(ctx context.Context) {
	p.mu.Lock()
	if p.n == 0 {
		p.mu.Unlock()
		return
	}
	idle := p.idle
	p.mu.Unlock()
	select {
	case <-idle:
	case <-ctx.Done():
	}
}

// open serves the network's agents to a grant of its own for one turn with
// token, until expires or until close, with the token as the caller's
// credential for every call, and only the tasks in sent to follow, answer or
// cancel.
func (n *taskNetwork) open(token string, agent caller.AgentName, sent *sentTasks, expires time.Time) (access *networkAccess, close func()) {
	g, err := n.newGrant(agent, sent)
	if err != nil {
		// Only a failing source of randomness gets here.
		panic(err)
	}
	end := g.begin(context.Background(), token, expires)
	return n.access(g), func() {
		end()
		n.mu.Lock()
		delete(n.grants, sha256.Sum256([]byte(g.bearer)))
		n.dropTickets(g)
		n.mu.Unlock()
		g.close()
	}
}

// newGrant makes a grant of agent's whose tools may use only the tasks in
// sent, with no turn yet.
func (n *taskNetwork) newGrant(agent caller.AgentName, sent *sentTasks) (*networkGrant, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	g := &networkGrant{bearer: hex.EncodeToString(b), opening: make(map[*http.ResponseController]struct{})}
	tasks := &caller.Client{
		Mesh:    grantClient(n.socket),
		BaseURL: "http://agentiscaled",
		Local:   grantClient(n.agentSocket),
		Self:    agent,
		Sent:    sent,
	}
	server := newNetworkServer(func(ctx context.Context) (*mcp.CallToolResult, listAgentsOut, error) {
		return n.listAgents(ctx, tasks)
	}, tasks)
	// A call ends with its turn, also one waiting for a task to settle.
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			n.calls.add()
			defer n.calls.done()
			t := g.current()
			// A request may take its time between its admission and
			// here: a tool call runs only while the bearer that sent it
			// still reaches g, so that one revoked with its turn
			// (networkAccess.ticket) runs nothing in a later turn.
			if method == "tools/call" && !n.reaches(req, g) {
				t = nil
			}
			if t == nil {
				// The session's own methods still work, so that it
				// lasts into the task's next turn.
				if method == "tools/call" {
					return nil, errors.New("your task has no network access now: its turn has ended, or its token could not be made")
				}
				return next(ctx, method, req)
			}
			// The call is the admitting turn's: every request it makes
			// carries that turn's token and ends with it (grantToken),
			// also once a later turn holds the grant.
			ctx, cancel := context.WithCancel(context.WithValue(ctx, grantTurnKey{}, t))
			defer cancel()
			defer context.AfterFunc(t.life, cancel)()
			return next(ctx, method, req)
		}
	})
	g.server = server
	// A task may wait for several answers without making an MCP request.
	// Its grant closes the sessions when the task ends.
	g.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	n.mu.Lock()
	n.grants[sha256.Sum256([]byte(g.bearer))] = g
	n.mu.Unlock()
	return g, nil
}

// newNetworkServer is a run's network server: its name, instructions and
// tools, which list agents with listAgents and reach tasks with tasks. The
// network bridge serves the same tools (networkTools).
func newNetworkServer(listAgents func(context.Context) (*mcp.CallToolResult, listAgentsOut, error), tasks *caller.Client) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: networkServerName, Version: "0.1.0"},
		&mcp.ServerOptions{Instructions: networkInstructions})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_agents",
		Description: "List the agents of your network that you can send tasks to: those on this node, whose peer_id is the one beside the list, and those on other nodes that are online now. An agent with draining set refuses new tasks; its reason says why, and drained says it has no task left (without it, it still finishes the ones it has). runtime, when present, says what runs the agent, and model which model it asks for: \"\" when it runs its runtime's default. isolation, when present, is the level its node says it runs the agent at: none, os (a sandbox) or vm; without it the node does not say.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listAgentsOut, error) {
		return listAgents(ctx)
	})
	caller.AddTools(server, tasks)
	return server
}

// mint asks the node for its own credential narrowed to A2A calls until
// expires, for the task claim names, and sealed, so that the run cannot
// narrow it into anything else or rename its task (RFC 8693 token exchange
// at the node's /oauth/token, which needs no control plane).
func (n *taskNetwork) mint(ctx context.Context, claim string, expires time.Time) (string, error) {
	return n.mintFrom(ctx, claim, expires, "")
}

// mintFrom is mint from subject, a credential in base64 such as an agent's
// own, instead of the node's: the node narrows and seals it the same way.
func (n *taskNetwork) mintFrom(ctx context.Context, claim string, expires time.Time, subject string) (string, error) {
	rule, err := protojson.Marshal(&api.TaskAuthorizationRule{
		Name:       claim,
		ExpireTime: timestamppb.New(expires),
		Rules:      []*api.TaskRule{{AllowedServices: []string{networkScope}}},
	})
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {api.GrantTypeTokenExchange}, "options": {string(rule)}, "seal": {"true"}}
	if subject != "" {
		form.Set("subject_token", subject)
		form.Set("subject_token_type", api.TokenTypeBiscuit)
	}
	body, err := n.post(ctx, "/oauth/token", form)
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("the node answered without a token")
	}
	return out.AccessToken, nil
}

// revoke makes the node refuse the token from now on (RFC 7009).
func (n *taskNetwork) revoke(ctx context.Context, token string) error {
	_, err := n.post(ctx, "/oauth/revoke", url.Values{"token": {token}})
	return err
}

func (n *taskNetwork) post(ctx context.Context, path string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.node.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var oauthErr struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &oauthErr)
		return nil, fmt.Errorf("%s: HTTP %d %s %s", path, resp.StatusCode, oauthErr.Error, oauthErr.Description)
	}
	return body, nil
}

type agentRow = caller.AgentRow
type listAgentsOut = caller.AgentList

func (n *taskNetwork) listAgents(ctx context.Context, tasks *caller.Client) (*mcp.CallToolResult, listAgentsOut, error) {
	info, err := tasks.LocalInfo(ctx)
	if err != nil {
		return nil, listAgentsOut{}, fmt.Errorf("list this node's agents: %w", err)
	}
	var providers []*api.DiscoveredProvider
	if n.discover != nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		providers, err = n.discover(ctx)
		if err != nil {
			return nil, listAgentsOut{}, fmt.Errorf("discover the network's agents: %w", err)
		}
	}
	out := caller.ListedAgents(info, tasks.Self, providers)
	b, _ := json.MarshalIndent(out, "", "  ")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, out, nil
}

// meshTokenClient dials socket and presents token on every request as the
// caller's Agent Mesh credential, which the node checks and acts under. Each
// request ends when life does, its response included.
func meshTokenClient(life context.Context, socket, token string) *http.Client {
	c := nodeclient.SocketClient(socket)
	c.Transport = meshToken{c.Transport, token, life}
	return c
}

type meshToken struct {
	next  http.RoundTripper
	token string
	life  context.Context
}

func (m meshToken) RoundTrip(r *http.Request) (*http.Response, error) {
	// A request made after its turn ended is not sent; cancellation
	// stops those already on their way.
	if m.life.Err() != nil {
		return nil, errors.New("the turn the request was made for has ended")
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(m.life, cancel)
	done := func() { stop(); cancel() }
	r = r.Clone(ctx)
	r.Header.Set(api.HeaderMeshAuthentication, "Bearer "+m.token)
	resp, err := m.next.RoundTrip(r)
	if err != nil {
		done()
		return nil, err
	}
	resp.Body = &bodyThen{ReadCloser: resp.Body, then: done}
	return resp, nil
}

// grantClient dials socket and presents, on every request, the token of
// the turn that admitted the tool call it is made for, and ends the
// request with that turn. A request made for no turn is not sent.
func grantClient(socket string) *http.Client {
	c := nodeclient.SocketClient(socket)
	c.Transport = grantToken{c.Transport}
	return c
}

// grantTurnKey keys the turn that admitted a tool call in its context.
type grantTurnKey struct{}

type grantToken struct{ next http.RoundTripper }

func (t grantToken) RoundTrip(r *http.Request) (*http.Response, error) {
	turn, _ := r.Context().Value(grantTurnKey{}).(*grantTurn)
	if turn == nil {
		return nil, errors.New("a network request made for no turn of the task")
	}
	if !time.Now().Before(turn.expires) {
		return nil, errors.New("the turn the request was made for has ended")
	}
	token, tokenExpires := turn.currentToken()
	if !time.Now().Before(tokenExpires) {
		return nil, errors.New("your task has no network token right now: your agent's own credential is being renewed; try again in a minute")
	}
	return meshToken{t.next, token, turn.life}.RoundTrip(r)
}

// bodyThen calls then once the body is closed.
type bodyThen struct {
	io.ReadCloser
	then func()
}

func (b *bodyThen) Close() error {
	err := b.ReadCloser.Close()
	b.then()
	return err
}

// reaches says whether the bearer that sent req still reaches g.
func (n *taskNetwork) reaches(req mcp.Request, g *networkGrant) bool {
	extra := req.GetExtra()
	if extra == nil || extra.Header == nil {
		return false
	}
	bearer, ok := strings.CutPrefix(extra.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.grants[sha256.Sum256([]byte(bearer))] == g
}

// wait waits for the tool calls being served to return.
func (n *taskNetwork) wait() { n.calls.wait(context.Background()) }

// holdRun counts an admitted turn of an agent served with n until the
// returned func is called: settle waits for it. A nil n counts nothing.
func (n *taskNetwork) holdRun() (release func()) {
	if n == nil {
		return func() {}
	}
	n.runs.add()
	return sync.OnceFunc(n.runs.done)
}

// networkTicketPath is where the network bridge redeems its ticket, beside
// the MCP endpoint.
const networkTicketPath = "/ticket"

// access is the way to g for a run.
func (n *taskNetwork) access(g *networkGrant) *networkAccess {
	return &networkAccess{
		URL:        n.url,
		Token:      g.bearer,
		ticket:     func() (string, func(), error) { return n.ticket(g) },
		turnBearer: func() (string, func(), error) { return n.alias(g) },
	}
}

// alias mints a bearer of its own that reaches g while g lasts, until
// revoke.
func (n *taskNetwork) alias(g *networkGrant) (bearer string, revoke func(), err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	alias := hex.EncodeToString(b)
	key := sha256.Sum256([]byte(alias))
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.grants[sha256.Sum256([]byte(g.bearer))] != g {
		return "", nil, errors.New("the task's network has closed")
	}
	n.grants[key] = g
	return alias, func() {
		n.mu.Lock()
		if n.grants[key] == g {
			delete(n.grants, key)
		}
		n.mu.Unlock()
	}, nil
}

// ticketURL is the ticket endpoint of the network whose MCP endpoint is
// mcpURL.
func ticketURL(mcpURL string) string {
	return strings.TrimSuffix(mcpURL, "/mcp") + networkTicketPath
}

// ticket mints a one-time ticket for a bearer of its own that reaches g,
// which only the first redeem within networkTicketTTL gets, while g is
// open. revoke drops the ticket and that bearer, so that a bridge that
// outlives its turn cannot reach g again.
func (n *taskNetwork) ticket(g *networkGrant) (ticket string, revoke func(), err error) {
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	t, alias := hex.EncodeToString(b[:32]), hex.EncodeToString(b[32:])
	now := time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.tickets == nil {
		n.tickets = map[[sha256.Size]byte]networkTicket{}
	}
	for k, v := range n.tickets {
		if !now.Before(v.expires) {
			delete(n.tickets, k)
		}
	}
	key := sha256.Sum256([]byte(t))
	n.tickets[key] = networkTicket{alias: alias, grant: g, expires: now.Add(networkTicketTTL)}
	return t, func() {
		n.mu.Lock()
		delete(n.tickets, key)
		if aliasKey := sha256.Sum256([]byte(alias)); n.grants[aliasKey] == g {
			delete(n.grants, aliasKey)
		}
		n.mu.Unlock()
	}, nil
}

// dropTickets forgets g's tickets and the bearers they redeemed. n.mu is
// held.
func (n *taskNetwork) dropTickets(g *networkGrant) {
	for k, v := range n.tickets {
		if v.grant == g {
			delete(n.tickets, k)
		}
	}
	for k, v := range n.grants {
		if v == g {
			delete(n.grants, k)
		}
	}
}

// redeem answers a ticket (POST, form field ticket) with its own bearer for
// its grant, once: the ticket is spent whatever the answer.
func (n *taskNetwork) redeem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// A client that stalls in the body does not hold the handler.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	t := r.PostFormValue("ticket")
	key := sha256.Sum256([]byte(t))
	n.mu.Lock()
	v, ok := n.tickets[key]
	delete(n.tickets, key)
	if ok && (n.grants[sha256.Sum256([]byte(v.grant.bearer))] != v.grant || !time.Now().Before(v.expires)) {
		ok = false
	}
	if ok {
		n.grants[sha256.Sum256([]byte(v.alias))] = v.grant
	}
	n.mu.Unlock()
	if t == "" || !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, v.alias)
}

// newAgentRun readies cmd, an agent's run that has not started, to run as
// runproc.New does, with caller.AgentRunEnv set for it and every process it
// starts: agentiscaled run there keeps to the run's turn (caller.InTurn).
func newAgentRun(cmd *exec.Cmd, grace time.Duration) *runproc.Run {
	if cmd.Env == nil {
		cmd.Env = cmd.Environ()
	}
	cmd.Env = append(withoutEnv(cmd.Env, []string{caller.AgentRunEnv}), caller.AgentRunEnv+"=1")
	return runproc.New(cmd, grace)
}
