package notify

import (
	"context"
	"fmt"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"zino-ci/internal/config"
)

func SendDeploymentFailure(ctx context.Context, email config.EmailConfig, jobID, repo, ref, message string, targets []string) error {
	if !emailEnabled(email) {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	subject := fmt.Sprintf("zino-ci deployment failed: %s %s", repo, ref)
	body := fmt.Sprintf(`zino-ci deployment failure

Job: %s
Repo: %s
Ref: %s
Targets: %s
Message: %s
Timestamp: %s
`,
		jobID,
		repo,
		ref,
		strings.Join(targets, ", "),
		message,
		time.Now().UTC().Format(time.RFC3339),
	)

	return Send(ctx, email, subject, body)
}

func Send(ctx context.Context, email config.EmailConfig, subject, body string) error {
	if !emailEnabled(email) {
		return nil
	}

	host := strings.TrimSpace(email.Host)
	port := strings.TrimSpace(email.Port)
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("invalid smtp port %q: %w", port, err)
	}

	message := strings.Join([]string{
		"From: " + email.From,
		"To: " + email.To,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		body,
	}, "\r\n")

	errCh := make(chan error, 1)
	go func() {
		auth := smtp.PlainAuth("", email.Username, email.Password, host)
		errCh <- smtp.SendMail(host+":"+port, auth, email.From, []string{email.To}, []byte(message))
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

func emailEnabled(e config.EmailConfig) bool {
	return strings.TrimSpace(e.Host) != "" &&
		strings.TrimSpace(e.Port) != "" &&
		strings.TrimSpace(e.Username) != "" &&
		strings.TrimSpace(e.Password) != "" &&
		strings.TrimSpace(e.Password) != "password" &&
		strings.TrimSpace(e.From) != "" &&
		strings.TrimSpace(e.To) != ""
}
