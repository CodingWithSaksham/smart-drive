package service

import (
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"

	"gopkg.in/gomail.v2"
)

// EmailSender is the interface AuthService depends on for sending OTP emails.
// Production uses EmailService; tests inject captureEmailSender to record
// sent OTPs without touching SMTP.
type EmailSender interface {
	SendOTPEmail(toEmail, otp string) error
}

type EmailService struct {
	cfg *config.Config
}

/*
Create new email service

Args:

	cfg (*config.Config): Application configuration

Returns:

	*EmailService: Initialized email service
*/
func NewEmailService(cfg *config.Config) *EmailService {
	return &EmailService{cfg: cfg}
}

/*
Send OTP verification email

Args:

	toEmail (string): Recipient email address
	otp (string): 6-digit OTP code

Returns:

	error: Email sending error if failed
*/
func (s *EmailService) SendOTPEmail(toEmail, otp string) error {
	m := gomail.NewMessage()
	m.SetHeader("From", s.cfg.Email.FromEmail)
	m.SetHeader("To", toEmail)
	m.SetHeader("Subject", "Verify Your Email Address")

	htmlBody := fmt.Sprintf(`
<!DOCTYPE html>
<html>
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
</head>
<body style="font-family: Arial, sans-serif; line-height: 1.6; color: #333; max-width: 600px; margin: 0 auto; padding: 20px;">
    <div style="background: linear-gradient(135deg, #667eea 0%%, #764ba2 100%%); padding: 30px; text-align: center; border-radius: 10px 10px 0 0;">
        <h1 style="color: white; margin: 0; font-size: 28px;">Email Verification</h1>
    </div>

    <div style="background: #f9f9f9; padding: 30px; border-radius: 0 0 10px 10px;">
        <p style="font-size: 16px; margin-bottom: 20px;">Hello,</p>

        <p style="font-size: 16px; margin-bottom: 20px;">
            Thank you for registering! To complete your registration, please use the verification code below:
        </p>

        <div style="background: white; padding: 20px; text-align: center; border-radius: 8px; margin: 30px 0; border: 2px dashed #667eea;">
            <p style="margin: 0; color: #666; font-size: 14px; margin-bottom: 10px;">Your verification code</p>
            <p style="margin: 0; font-size: 36px; font-weight: bold; color: #667eea; letter-spacing: 8px;">%s</p>
        </div>

        <p style="font-size: 14px; color: #666; margin-bottom: 10px;">
            This code will expire in <strong>5 minutes</strong>.
        </p>

        <p style="font-size: 14px; color: #666; margin-bottom: 20px;">
            If you didn't request this code, please ignore this email.
        </p>

        <hr style="border: none; border-top: 1px solid #ddd; margin: 30px 0;">

        <p style="font-size: 12px; color: #999; text-align: center; margin: 0;">
            This is an automated message, please do not reply.
        </p>
    </div>
</body>
</html>
`, otp)

	m.SetBody("text/html", htmlBody)

	d := gomail.NewDialer(
		s.cfg.Email.SMTPHost,
		s.cfg.Email.SMTPPort,
		s.cfg.Email.SMTPUser,
		s.cfg.Email.SMTPPassword,
	)

	if err := d.DialAndSend(m); err != nil {
		return fmt.Errorf("failed to send email: %w", err)
	}

	return nil
}
