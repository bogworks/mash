**Some long messages now fold at 80 columns as intended.** Width is counted in terminal columns, so East Asian wide
characters and emoji count as two. When `mashctl endpoint create` or `reissue` refuses a file whose path has spaces in
it and the message would pass 80 columns, the path now goes on a line of its own
([issue 2443](https://github.com/bogworks/mash/issues/2443)).
