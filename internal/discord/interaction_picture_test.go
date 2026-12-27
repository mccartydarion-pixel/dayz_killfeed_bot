package discord

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// pictureTransport refuses every request that carries a file.
type pictureTransport struct {
	uploadTransport
	refuse bool
}

func (p *pictureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := p.uploadTransport.RoundTrip(req)
	if last := p.reqs[len(p.reqs)-1]; p.refuse && last.fileName != "" {
		res.StatusCode, res.Body = http.StatusBadRequest, io.NopCloser(strings.NewReader(`{"message":"no files","code":50000}`))
	}
	return res, err
}

func pictureReply() *discordgo.InteractionResponseData {
	return &discordgo.InteractionResponseData{
		Embeds:      []*discordgo.MessageEmbed{{Title: "Balance", Image: &discordgo.MessageEmbedImage{URL: "attachment://card.png"}}},
		Files:       []*discordgo.File{{Name: "card.png", ContentType: "image/png", Reader: strings.NewReader("PNG")}},
		Attachments: &[]*discordgo.MessageAttachment{},
	}
}

func TestAnswerWithAPicture(t *testing.T) {
	for _, c := range []struct {
		name     string
		deferred AckMode
		refuse   bool
		send     func(*discordgo.Session, *discordgo.InteractionCreate, *discordgo.InteractionResponseData)
	}{
		{"private", 0, false, respondPrivate}, {"private refused", 0, true, respondPrivate}, {"private late", AckPrivate, false, respondPrivate}, {"private late refused", AckPrivate, true, respondPrivate},
		{"update", 0, false, respondUpdate}, {"update refused", 0, true, respondUpdate}, {"update late", AckUpdate, false, respondUpdate}, {"update late refused", AckUpdate, true, respondUpdate},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := discordgo.New("Bot test")
			rec := &pictureTransport{refuse: c.refuse}
			s.Client = &http.Client{Transport: rec}
			i := cardInteraction("pic-"+strings.ReplaceAll(c.name, " ", "-"), "u1")
			i.Data = discordgo.ApplicationCommandInteractionData{Name: "bank"}
			t.Cleanup(func() { deferredReplies.Delete(i.ID) })
			if c.deferred != 0 && !deferAs(s, i, c.deferred) {
				t.Fatal("not deferred")
			}
			rec.reqs = nil
			c.send(s, i, pictureReply())
			want := 1
			if c.refuse {
				want = 2
			}
			if len(rec.reqs) != want {
				t.Fatalf("%d requests, want %d: %+v", len(rec.reqs), want, rec.reqs)
			}
			first, last := rec.reqs[0], rec.reqs[want-1]
			if first.fileName != "card.png" || string(first.fileBody) != "PNG" || !strings.Contains(first.json, "attachment://card.png") || !strings.Contains(first.json, `"attachments":[]`) {
				t.Fatalf("%+v", first)
			}
			if c.refuse && (last.fileName != "" || strings.Contains(last.json, "attachment://") || !strings.Contains(last.json, "Balance")) {
				t.Fatalf("the plain answer is %+v", last)
			}
		})
	}
}

func TestLatePictureIsAnEditOfTheAnswer(t *testing.T) {
	s, _ := discordgo.New("Bot test")
	rec := &pictureTransport{}
	s.Client = &http.Client{Transport: rec}
	i := cardInteraction("pic-add", "u1")
	i.Data = discordgo.ApplicationCommandInteractionData{Name: "bank"}
	t.Cleanup(func() { deferredReplies.Delete(i.ID) })
	d := pictureReply()
	if AddPicture(s, i, d.Embeds, d.Files[0]) || len(rec.reqs) != 0 {
		t.Fatal("a picture was added to an answer that doesn't exist")
	}
	respondPrivate(s, i, &discordgo.InteractionResponseData{Content: "soon"})
	if !AddPicture(s, i, d.Embeds, d.Files[0]) {
		t.Fatal("not added")
	}
	if last := rec.reqs[len(rec.reqs)-1]; last.method != http.MethodPatch || last.fileName != "card.png" || strings.Contains(last.json, `"components"`) || strings.Contains(last.json, `"content"`) {
		t.Fatalf("%+v", last)
	}
}
