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
	tb "gopkg.in/tucnak/telebot.v2"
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
)

var (
	config            Config
	pendingChallenges sync.Map // chatUser -> challenge message ID
	bannedUsers       sync.Map // chatUser -> *bannedEntry, for join/leave message cleanup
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

	bot.Handle("/healthz", func(m *tb.Message) {
		msg := "I'm OK"
		if _, err := bot.Send(m.Chat, msg); err != nil {
			log.Println(err)
		}
		log.Printf("Healthz request from user: %v\n in chat: %v", m.Sender, m.Chat)
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Println("Bot started!")
	go bot.Start()

	<-ctx.Done()
	log.Println("Shutdown signal received, exiting...")
	bot.Stop()
}

// chatUser identifies a user within a specific chat, so captcha state
// from one group never leaks into another.
type chatUser struct {
	chat int64
	user int64
}

// bannedEntry marks a user banned by the bot so the resulting
// "user left" service message can be cleaned up.
type bannedEntry struct{}

// bannedTTL bounds how long a ban marker is kept when no "user left"
// service message arrives (e.g. the user had already left).
const bannedTTL = time.Minute

func challengeUser(m *tb.Message) {
	if m.UserJoined == nil || m.Sender == nil || m.UserJoined.ID != m.Sender.ID {
		return
	}
	log.Printf("User: %v joined the chat: %v", m.UserJoined, m.Chat)

	if member, err := bot.ChatMemberOf(m.Chat, m.UserJoined); err == nil {
		if member.Role == tb.Restricted {
			log.Printf("User: %v already restricted in chat: %v", m.UserJoined, m.Chat)
			return
		}
	}

	if err := setPermissions(m.Chat, m.UserJoined, false); err != nil {
		log.Printf("Can't restrict user %v in chat %v: %v", m.UserJoined, m.Chat, err)
	}

	inlineKeys := [][]tb.InlineButton{{tb.InlineButton{
		Unique: "challenge_btn",
		Text:   config.ButtonText,
	}}}

	challengeMsg, err := bot.Reply(m, config.WelcomeMessage, &tb.ReplyMarkup{InlineKeyboard: inlineKeys})
	if err != nil {
		log.Printf("Can't send challenge msg: %v", err)
		return
	}

	key := chatUser{chat: m.Chat.ID, user: m.UserJoined.ID}
	pendingChallenges.Store(key, challengeMsg.ID)

	time.AfterFunc(config.welcomeTimeout, func() {
		// CompareAndDelete makes passing and timing out mutually exclusive:
		// whichever happens first wins, the other becomes a no-op.
		if !pendingChallenges.CompareAndDelete(key, challengeMsg.ID) {
			return
		}

		if config.DeleteJoinMsgOnFail == "yes" {
			marker := &bannedEntry{}
			bannedUsers.Store(key, marker)
			time.AfterFunc(bannedTTL, func() { bannedUsers.CompareAndDelete(key, marker) })
		}
		chatMember := tb.ChatMember{User: m.UserJoined, RestrictedUntil: getBanDuration()}
		if err := bot.Ban(m.Chat, &chatMember); err != nil {
			log.Printf("Can't ban user %v in chat %v: %v", m.UserJoined, m.Chat, err)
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
			if err := bot.Delete(m); err != nil {
				log.Println(err)
			}
		}

		log.Printf("User: %v was banned in chat: %v for: %v minutes", m.UserJoined, m.Chat, config.BanDurations)
	})
}

// passChallenge is used when user passed the validation
func passChallenge(c *tb.Callback) {
	if c.Message == nil || c.Message.Chat == nil || c.Sender == nil {
		return
	}
	key := chatUser{chat: c.Message.Chat.ID, user: c.Sender.ID}
	if !pendingChallenges.CompareAndDelete(key, c.Message.ID) {
		if err := bot.Respond(c, &tb.CallbackResponse{Text: "This button isn't for you"}); err != nil {
			log.Println(err)
		}
		return
	}

	if err := setPermissions(c.Message.Chat, c.Sender, true); err != nil {
		log.Printf("Can't lift restrictions for user %v in chat %v: %v", c.Sender, c.Message.Chat, err)
	}

	switch config.SuccessMessageStrategy {
	case "show":
		if _, err := bot.Edit(c.Message, config.AfterSuccessMessage); err != nil {
			log.Println(err)
		}
	case "del":
		if err := bot.Delete(c.Message); err != nil {
			log.Println(err)
		}
	}

	log.Printf("User: %v passed the challenge in chat: %v", c.Sender, c.Message.Chat)
	if err := bot.Respond(c, &tb.CallbackResponse{Text: "Validation passed!"}); err != nil {
		log.Println(err)
	}
}

// handleUserLeft deletes the "bot removed user" message for banned users
func handleUserLeft(m *tb.Message) {
	if m.UserLeft == nil || m.Chat == nil {
		return
	}
	if _, wasBanned := bannedUsers.LoadAndDelete(chatUser{chat: m.Chat.ID, user: m.UserLeft.ID}); wasBanned {
		if err := bot.Delete(m); err != nil {
			log.Println(err)
		}
	}
}

// chatPermissions mirrors the Bot API ChatPermissions object. telebot.v2
// predates it and sends legacy top-level fields, so it is sent explicitly.
type chatPermissions struct {
	CanSendMessages       bool `json:"can_send_messages"`
	CanSendAudios         bool `json:"can_send_audios"`
	CanSendDocuments      bool `json:"can_send_documents"`
	CanSendPhotos         bool `json:"can_send_photos"`
	CanSendVideos         bool `json:"can_send_videos"`
	CanSendVideoNotes     bool `json:"can_send_video_notes"`
	CanSendVoiceNotes     bool `json:"can_send_voice_notes"`
	CanSendPolls          bool `json:"can_send_polls"`
	CanSendOtherMessages  bool `json:"can_send_other_messages"`
	CanAddWebPagePreviews bool `json:"can_add_web_page_previews"`
}

func allPermissions(allowed bool) chatPermissions {
	return chatPermissions{
		CanSendMessages:       allowed,
		CanSendAudios:         allowed,
		CanSendDocuments:      allowed,
		CanSendPhotos:         allowed,
		CanSendVideos:         allowed,
		CanSendVideoNotes:     allowed,
		CanSendVoiceNotes:     allowed,
		CanSendPolls:          allowed,
		CanSendOtherMessages:  allowed,
		CanAddWebPagePreviews: allowed,
	}
}

// setPermissions mutes the user (allowed=false) or lifts all restrictions
// (allowed=true) via restrictChatMember. until_date 0 means "forever".
func setPermissions(chat *tb.Chat, user *tb.User, allowed bool) error {
	_, err := bot.Raw("restrictChatMember", map[string]any{
		"chat_id":     chat.ID,
		"user_id":     user.ID,
		"permissions": allPermissions(allowed),
		"until_date":  0,
	})
	return err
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
		Transport: &http.Transport{DialContext: ctxDialer.DialContext},
	}, nil
}
