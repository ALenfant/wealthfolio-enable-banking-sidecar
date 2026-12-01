# Checks a Wealthfolio image before upgrading to it, e.g.
#   make wf-check WF_IMAGE=wealthfolio/wealthfolio:latest
WF_IMAGE ?= wealthfolio/wealthfolio:latest

.PHONY: wf-check
wf-check:
	scripts/wf-upgrade-check.sh $(WF_IMAGE)
