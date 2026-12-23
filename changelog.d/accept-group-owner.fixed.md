**An agent run by the SAP Go SDK's host shows as online.** `mash who` listed such an agent as offline and `mash prompt`
refused it, although it was running, unless its address had the same word as owner and group. Both now work with any
mash address, when the host signs its registration with that endpoint's credentials
([#2628](https://github.com/bogworks/mash/issues/2628),
[ADR 0260](https://github.com/bogworks/mash/blob/main/docs/decisions/0260-a-registration-may-carry-the-group-in-its-owner-field.md)).
