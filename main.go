package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/viper"
	"golang.org/x/net/proxy"
	tb "gopkg.in/telebot.v4"
)

// Config struct for toml config file
type Config struct {
	ButtonText             string `mapstructure:"button_text"`
	WelcomeMessage         string `mapstructure:"welcome_message"`
	AfterSuccessMessage    string `mapstructure:"after_success_message"`
	AfterFailMessage       string `mapstructure:"after_fail_message"`
	SuccessMessageStrategy string `mapstructure:"success_message_strategy"`
	FailMessageStrategy    string `mapstructure:"fail_message_strategy"`
	WelcomeTimeout         string `mapstructure:"welcome_timeout"`
	BanDurations           string `mapstructure:"ban_duration"`
	DeleteJoinMsgOnFail    string `mapstructure:"delete_join_message_on_fail"`
	UseSocks5Proxy         string `mapstructure:"use_socks5_proxy"`
	Socks5Address          string `mapstructure:"socks5_address"`
	Socks5Port             string `mapstructure:"socks5_port"`
	Socks5Login            string `mapstructure:"socks5_login"`
	Socks5Password         string `mapstructure:"socks5_password"`

	welcomeTimeout time.Duration
	banDuration    time.Duration
}

const (
	tgtoken    = "TGTOKEN"
	configPath = "CONFIG_PATH"

	// shutdownTimeout caps how long we wait for an in-flight long poll.
	shutdownTimeout = 3 * time.Second
	// httpTimeout matches telebot's default client timeout.
	httpTimeout = time.Minute
)

var (
	config            Config
	pendingChallenges sync.Map // chatUser -> challenge message ID
	bannedUsers       sync.Map // chatUser -> *bannedEntry, for join/leave message cleanup
	startedJoins      sync.Map // joinKey -> struct{}, dedupes multi-user join updates
	bot               *tb.Bot

	tokenRe = regexp.MustCompile(`^[0-9]+:.+$`)
)

func init() {
	err := readConfig()
	if err != nil {
		log.Fatalf("Cannot read config file. Error: %v", err)
	}
}

func main() {
	token, err := getToken(tgtoken)
	if err != nil {
		log.Fatalln(err)
	}
	log.Println("Telegram Bot Token successfully obtained from env variable $TGTOKEN")

	var httpClient *http.Client
	if config.UseSocks5Proxy == "yes" {
		httpClient, err = initSocks5Client()
		if err != nil {
			log.Fatalln(err)
		}
	}

	bot, err = tb.NewBot(tb.Settings{
		Token:  token,
		Poller: &tb.LongPoller{Timeout: 10 * time.Second},
		Client: httpClient,
	})
	if err != nil {
		log.Fatalf("Cannot start bot. Error: %v\n", err)
	}

	bot.Handle(tb.OnUserJoined, challengeUser)
	bot.Handle(tb.OnCallback, passChallenge)
	bot.Handle(tb.OnUserLeft, handleUserLeft)

	bot.Handle("/healthz", healthz)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Println("Bot started!")
	go bot.Start()

	<-ctx.Done()
	log.Println("Shutdown signal received, exiting...")
	stopped := make(chan struct{})
	go func() {
		bot.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(shutdownTimeout):
		log.Println("Poller didn't stop in time, exiting anyway")
	}
}

// chatUser identifies a user within a specific chat, so captcha state
// from one group never leaks into another.
type chatUser struct {
	chat int64
	user int64
}

// joinKey identifies a join service message.
type joinKey struct {
	chat int64
	msg  int
}

// bannedEntry marks a user banned by the bot so the resulting
// "user left" service message can be cleaned up.
type bannedEntry struct{}

// bannedTTL bounds how long a ban marker is kept when no "user left"
// service message arrives (e.g. the user had already left).
const bannedTTL = time.Minute

func healthz(c tb.Context) error {
	log.Printf("Healthz request from user: %v in chat: %v", c.Sender(), c.Chat())
	return c.Send("I'm OK")
}

// joinedSelf returns the user from a join message who joined on their own.
// Users added by someone else are trusted and not challenged. telebot
// reuses one Message across concurrent handlers for multi-user joins, so
// the full UsersJoined list is inspected here instead of m.UserJoined.
func joinedSelf(m *tb.Message) *tb.User {
	if m == nil || m.Sender == nil {
		return nil
	}
	for i := range m.UsersJoined {
		if m.UsersJoined[i].ID == m.Sender.ID {
			return &m.UsersJoined[i]
		}
	}
	// Only fall back to UserJoined when there is no list: for list-only
	// updates telebot writes UserJoined concurrently with this handler.
	if len(m.UsersJoined) == 0 && m.UserJoined != nil && m.UserJoined.ID == m.Sender.ID {
		return m.UserJoined
	}
	return nil
}

func challengeUser(c tb.Context) error {
	m := c.Message()
	user := joinedSelf(m)
	if user == nil || m.Chat == nil {
		return nil
	}
	key := chatUser{chat: m.Chat.ID, user: user.ID}
	// Multi-user joins fire this handler once per user with the same message;
	// only the first invocation for this message may start a challenge.
	if _, dup := startedJoins.LoadOrStore(joinKey{chat: m.Chat.ID, msg: m.ID}, struct{}{}); dup {
		return nil
	}
	time.AfterFunc(bannedTTL, func() { startedJoins.Delete(joinKey{chat: m.Chat.ID, msg: m.ID}) })

	log.Printf("User: %v joined the chat: %v", user, m.Chat)

	if member, err := bot.ChatMemberOf(m.Chat, user); err == nil {
		if member.Role == tb.Restricted {
			log.Printf("User: %v already restricted in chat: %v", user, m.Chat)
			return nil
		}
	}

	if err := setPermissions(m.Chat, user, false); err != nil {
		log.Printf("Can't restrict user %v in chat %v: %v", user, m.Chat, err)
	}

	markup := &tb.ReplyMarkup{InlineKeyboard: [][]tb.InlineButton{{{
		Unique: "challenge_btn",
		Text:   config.ButtonText,
	}}}}

	challengeMsg, err := bot.Reply(m, config.WelcomeMessage, markup)
	if err != nil {
		return fmt.Errorf("can't send challenge msg: %w", err)
	}

	pendingChallenges.Store(key, challengeMsg.ID)

	time.AfterFunc(config.welcomeTimeout, func() {
		// CompareAndDelete makes passing and timing out mutually exclusive:
		// whichever happens first wins, the other becomes a no-op.
		if !pendingChallenges.CompareAndDelete(key, challengeMsg.ID) {
			return
		}
		failChallenge(m, user, challengeMsg, key)
	})
	return nil
}

// failChallenge bans a user who didn't pass in time and cleans up messages.
func failChallenge(joinMsg *tb.Message, user *tb.User, challengeMsg *tb.Message, key chatUser) {
	if config.DeleteJoinMsgOnFail == "yes" {
		marker := &bannedEntry{}
		bannedUsers.Store(key, marker)
		time.AfterFunc(bannedTTL, func() { bannedUsers.CompareAndDelete(key, marker) })
	}
	member := &tb.ChatMember{User: user, RestrictedUntil: getBanDuration()}
	if err := bot.Ban(joinMsg.Chat, member); err != nil {
		log.Printf("Can't ban user %v in chat %v: %v", user, joinMsg.Chat, err)
		bannedUsers.Delete(key)
	}

	switch config.FailMessageStrategy {
	case "show":
		if _, err := bot.Edit(challengeMsg, config.AfterFailMessage); err != nil {
			log.Println(err)
		}
	case "del":
		if err := bot.Delete(challengeMsg); err != nil {
			log.Println(err)
		}
	}
	// Delete join message if configured (prevents spam advertising via usernames)
	if config.DeleteJoinMsgOnFail == "yes" {
		if err := bot.Delete(joinMsg); err != nil {
			log.Println(err)
		}
	}

	log.Printf("User: %v was banned in chat: %v for: %v minutes", user, joinMsg.Chat, config.BanDurations)
}

// passChallenge is used when user passed the validation
func passChallenge(c tb.Context) error {
	cb := c.Callback()
	if cb == nil || cb.Message == nil || cb.Message.Chat == nil || cb.Sender == nil {
		return nil
	}
	key := chatUser{chat: cb.Message.Chat.ID, user: cb.Sender.ID}
	if !pendingChallenges.CompareAndDelete(key, cb.Message.ID) {
		return c.Respond(&tb.CallbackResponse{Text: "This button isn't for you"})
	}

	if err := setPermissions(cb.Message.Chat, cb.Sender, true); err != nil {
		log.Printf("Can't lift restrictions for user %v in chat %v: %v", cb.Sender, cb.Message.Chat, err)
	}

	switch config.SuccessMessageStrategy {
	case "show":
		if _, err := bot.Edit(cb.Message, config.AfterSuccessMessage); err != nil {
			log.Println(err)
		}
	case "del":
		if err := bot.Delete(cb.Message); err != nil {
			log.Println(err)
		}
	}

	log.Printf("User: %v passed the challenge in chat: %v", cb.Sender, cb.Message.Chat)
	return c.Respond(&tb.CallbackResponse{Text: "Validation passed!"})
}

// handleUserLeft deletes the "bot removed user" message for banned users
func handleUserLeft(c tb.Context) error {
	m := c.Message()
	if m == nil || m.UserLeft == nil || m.Chat == nil {
		return nil
	}
	if _, wasBanned := bannedUsers.LoadAndDelete(chatUser{chat: m.Chat.ID, user: m.UserLeft.ID}); wasBanned {
		return bot.Delete(m)
	}
	return nil
}

// allPermissions returns a ChatPermissions set with every member permission
// set to allowed. Passing true for all permissions lifts restrictions; the
// chat's default permissions still apply on top.
func allPermissions(allowed bool) tb.Rights {
	return tb.Rights{
		CanSendMessages:   allowed,
		CanSendAudios:     allowed,
		CanSendDocuments:  allowed,
		CanSendPhotos:     allowed,
		CanSendVideos:     allowed,
		CanSendVideoNotes: allowed,
		CanSendVoiceNotes: allowed,
		CanSendPolls:      allowed,
		CanSendOther:      allowed,
		CanAddPreviews:    allowed,
		CanChangeInfo:     allowed,
		CanInviteUsers:    allowed,
		CanPinMessages:    allowed,
		CanManageTopics:   allowed,
		// Bot API 10.x member permissions; if omitted they'd be sent as false.
		CanReactToMessages: allowed,
		CanEditTag:         allowed,
	}
}

// setPermissions mutes the user (allowed=false) or lifts all restrictions
// (allowed=true). RestrictedUntil 0 means "forever".
func setPermissions(chat *tb.Chat, user *tb.User, allowed bool) error {
	return bot.Restrict(chat, &tb.ChatMember{User: user, Rights: allPermissions(allowed)})
}

func readConfig() (err error) {
	v := viper.New()
	path, ok := os.LookupEnv(configPath)
	if ok {
		v.SetConfigName("config")
		v.AddConfigPath(path)
	}
	v.SetConfigName("config")
	v.AddConfigPath(".")

	if err = v.ReadInConfig(); err != nil {
		return err
	}
	var parsed Config
	if err = v.Unmarshal(&parsed); err != nil {
		return err
	}
	if err = parsed.validateDurations(); err != nil {
		return err
	}
	config = parsed
	return
}

func (c *Config) validateDurations() error {
	// Bound the integer before multiplication to avoid time.Duration overflow.
	const maxTimeoutSeconds = int64(1<<63-1) / int64(time.Second)
	n, err := strconv.ParseInt(c.WelcomeTimeout, 10, 64)
	if err != nil || n < 1 || n > maxTimeoutSeconds {
		return fmt.Errorf("welcome_timeout must be an integer from 1 to %d seconds, got %q", maxTimeoutSeconds, c.WelcomeTimeout)
	}
	c.welcomeTimeout = time.Duration(n) * time.Second

	if c.BanDurations == "forever" {
		c.banDuration = 0
		return nil
	}
	// Telegram treats bans shorter than 30 seconds or longer than 366 days
	// as permanent. Whole minutes therefore must be within this range.
	const maxBanMinutes = 366 * 24 * 60
	n, err = strconv.ParseInt(c.BanDurations, 10, 64)
	if err != nil || n < 1 || n > maxBanMinutes {
		return fmt.Errorf("ban_duration must be \"forever\" or an integer from 1 to %d minutes, got %q", maxBanMinutes, c.BanDurations)
	}
	c.banDuration = time.Duration(n) * time.Minute
	return nil
}

func getToken(key string) (string, error) {
	token, ok := os.LookupEnv(key)
	if !ok {
		return "", fmt.Errorf("env variable %s isn't set", key)
	}
	if !tokenRe.MatchString(token) {
		return "", errors.New("telegram bot token is malformed: expected format <bot_id>:<secret>; provide a correct token through env variable TGTOKEN")
	}
	return token, nil
}

func getBanDuration() int64 {
	if config.BanDurations == "forever" {
		return tb.Forever()
	}
	return time.Now().Add(config.banDuration).Unix()
}

func initSocks5Client() (*http.Client, error) {
	addr := net.JoinHostPort(config.Socks5Address, config.Socks5Port)
	var auth *proxy.Auth
	if config.Socks5Login != "" || config.Socks5Password != "" {
		auth = &proxy.Auth{User: config.Socks5Login, Password: config.Socks5Password}
	}
	dialer, err := proxy.SOCKS5("tcp", addr, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("cannot init socks5 proxy client dialer: %w", err)
	}
	ctxDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil, errors.New("socks5 dialer does not support DialContext")
	}

	return &http.Client{
		Timeout:   httpTimeout,
		Transport: &http.Transport{DialContext: ctxDialer.DialContext},
	}, nil
}
