# mam-spender

MyAnonamouse caps bonus points at 99,999, and it's easy to forget to spend them. This does it for you: it keeps your VIP topped up and puts the rest into upload credit or freeleech wedges.

To start it:

```bash
docker compose up -d
```

Then go to http://127.0.0.1:8765 and paste in a `mam_id`. Make a new session for it on MAM's Security page, because sharing one with another app can log you both out.

It starts in dry run, so it only tells you what it would buy. Turn that off when you're happy with it.

If you want a password, or want to open it from another device, copy `.env.example` to `.env` and change it there.
