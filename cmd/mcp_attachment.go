package cmd

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"github.com/gotd/td/tg"
	"github.com/krau/mygotg/ext"
	"github.com/krau/mygotg/functions"

	"github.com/krau/btts/bot"
	"github.com/krau/btts/engine"
	"github.com/krau/btts/internal/mcpserver"
	"github.com/krau/btts/service"
	"github.com/krau/btts/types"
	"github.com/krau/btts/userclient"
	"github.com/krau/btts/utils"
)

type mcpAttachmentLoader struct{}

func fetchTGMessage(chatID int64, messageID int) (*tg.Message, error) {
	var msg *tg.Message
	var err error
	if b := bot.GetBot(); b != nil {
		if ectx := b.GetContext(); ectx != nil {
			msg, err = utils.GetMessageByID(ectx, chatID, messageID)
			if err == nil && msg != nil {
				return msg, nil
			}
		}
	}
	if uc := userclient.GetUserClient(); uc != nil {
		var ectx *ext.Context = uc.GetContext()
		if ectx != nil {
			msg, err = utils.GetMessageByID(ectx, chatID, messageID)
			if err == nil && msg != nil {
				return msg, nil
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch message %d in chat %d: %w", messageID, chatID, err)
	}
	return nil, fmt.Errorf("message %d in chat %d not found", messageID, chatID)
}

func (mcpAttachmentLoader) Inspect(_ context.Context, chatID int64, messageID int) (*mcpserver.AttachmentMeta, error) {
	msg, err := fetchTGMessage(chatID, messageID)
	if err != nil {
		return nil, err
	}
	if msg.Media == nil {
		return nil, fmt.Errorf("message %d in chat %d has no media attachment", messageID, chatID)
	}

	meta := &mcpserver.AttachmentMeta{
		ChatID:    chatID,
		MessageID: messageID,
		Caption:   strings.TrimSpace(msg.GetMessage()),
	}

	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photoClass, ok := m.GetPhoto()
		if !ok {
			return nil, fmt.Errorf("photo in message %d is empty", messageID)
		}
		photo, ok := photoClass.AsNotEmpty()
		if !ok {
			return nil, fmt.Errorf("photo in message %d is empty", messageID)
		}
		meta.IsPhoto = true
		meta.MessageType = types.MessageTypePhoto
		meta.MIMEType = "image/jpeg"
		meta.Size = engine.MediaSize(m)
		if name, err := functions.GetMediaFileName(m); err == nil && strings.TrimSpace(name) != "" {
			meta.FileName = name
		} else {
			meta.FileName = fmt.Sprintf("photo_%d.jpg", photo.GetID())
		}
		for _, sz := range photo.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				if s.W > meta.Width {
					meta.Width, meta.Height = s.W, s.H
				}
			case *tg.PhotoSizeProgressive:
				if s.W > meta.Width {
					meta.Width, meta.Height = s.W, s.H
				}
			}
		}
		return meta, nil

	case *tg.MessageMediaDocument:
		docClass, ok := m.GetDocument()
		if !ok {
			return nil, fmt.Errorf("document in message %d is empty", messageID)
		}
		doc, ok := docClass.AsNotEmpty()
		if !ok {
			return nil, fmt.Errorf("document in message %d is empty", messageID)
		}
		meta.Size = doc.Size
		meta.MessageType = types.MessageTypeDocument
		attrs := doc.GetAttributes()
		meta.IsSticker = types.IsStickerDocument(attrs)

		for _, attr := range attrs {
			switch a := attr.(type) {
			case *tg.DocumentAttributeFilename:
				meta.FileName = a.GetFileName()
			case *tg.DocumentAttributeImageSize:
				meta.Width = a.GetW()
				meta.Height = a.GetH()
			case *tg.DocumentAttributeAnimated:
				meta.IsAnimated = true
				meta.MessageType = types.MessageTypeVideo
			case *tg.DocumentAttributeVideo:
				meta.Width = a.GetW()
				meta.Height = a.GetH()
				meta.DurationSec = int(a.GetDuration())
				meta.IsRoundVideo = a.GetRoundMessage()
				meta.MessageType = types.MessageTypeVideo
			case *tg.DocumentAttributeAudio:
				meta.DurationSec = a.GetDuration()
				meta.IsVoice = a.GetVoice()
				if title, ok := a.GetTitle(); ok {
					meta.AudioTitle = title
				}
				if perf, ok := a.GetPerformer(); ok {
					meta.AudioPerformer = perf
				}
				if a.GetVoice() {
					meta.MessageType = types.MessageTypeVoice
				} else {
					meta.MessageType = types.MessageTypeAudio
				}
			}
		}

		rawMIME := doc.GetMimeType()
		if meta.FileName == "" {
			if mmt := mimetype.Lookup(rawMIME); mmt != nil {
				meta.FileName = fmt.Sprintf("%d%s", doc.GetID(), mmt.Extension())
			} else {
				meta.FileName = fmt.Sprintf("%d", doc.GetID())
			}
		}
		effective := types.EffectiveMIME(rawMIME, meta.FileName)
		if effective == "" || effective == "application/octet-stream" {
			if extMIME := mime.TypeByExtension(filepath.Ext(meta.FileName)); extMIME != "" {
				effective = extMIME
			}
		}
		if effective == "" && meta.IsVoice {
			effective = "audio/ogg"
		}
		meta.MIMEType = effective
		if !meta.IsAnimated && !meta.IsSticker && meta.MessageType == types.MessageTypeDocument {
			switch effective {
			case "image/jpeg", "image/jpg", "image/png", "image/webp":
				meta.MessageType = types.MessageTypePhoto
			}
		}
		return meta, nil

	default:
		return nil, fmt.Errorf("message %d in chat %d does not contain a downloadable file or image attachment (%T)", messageID, chatID, msg.Media)
	}
}

func (mcpAttachmentLoader) Download(ctx context.Context, chatID int64, messageID int, maxBytes int64) ([]byte, string, string, error) {
	reader, err := service.GetTGFileReaderWithSizeLimit(ctx, chatID, messageID, maxBytes)
	if err != nil {
		return nil, "", "", err
	}
	defer reader.Close()

	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, "", "", fmt.Errorf("%w: data exceeds %d bytes", utils.ErrMediaTooLarge, maxBytes)
	}
	mimeType := mime.TypeByExtension(filepath.Ext(reader.Name))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	return data, mimeType, reader.Name, nil
}
