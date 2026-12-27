**`mash read` and `mash inbox` no longer show a message that a program using the Go package refused.** They now show
mail from a sender who has left the directory only when `mash serve` itself checked it and kept it
([issue 3203](https://github.com/bogworks/mash/issues/3203)).
